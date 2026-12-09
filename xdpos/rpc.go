// Package xdpos adapts an XDPoS (XDC Network) chain to the Ethereum beacon-node
// REST API, so that an unmodified dora explorer can index it.
//
// XDPoS has no beacon chain. This package synthesizes one from the execution
// chain: V2 rounds become slots, masternodes become validators, quorum
// certificates become attestations and XDPoS's 3-chain commit becomes finality.
// See xdpos/README.md for the full mapping.
package xdpos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// RPC is a minimal JSON-RPC client for one or more XDC nodes of the same
// chain. On a transport error it fails over to the next endpoint.
type RPC struct {
	urls []string
	cur  atomic.Uint32
	hc   *http.Client
	id   atomic.Uint64
}

func NewRPC(urls ...string) *RPC {
	return &RPC{urls: urls, hc: &http.Client{Timeout: 60 * time.Second}}
}

// URL is the endpoint currently in use.
func (r *RPC) URL() string { return r.urls[int(r.cur.Load())%len(r.urls)] }

type rpcReq struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type rpcResp struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// BatchElem is one call of a batch request.
type BatchElem struct {
	Method string
	Params []any
	Result any
	Err    error
}

func (r *RPC) post(ctx context.Context, body any) ([]byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < len(r.urls); attempt++ {
		idx := r.cur.Load()
		out, err := r.postTo(ctx, r.urls[int(idx)%len(r.urls)], data)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		r.cur.CompareAndSwap(idx, idx+1) // transport/http error: try the next node
	}
	return nil, lastErr
}

func (r *RPC) postTo(ctx context.Context, url string, data []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rpc http %d: %s", resp.StatusCode, string(out))
	}
	return out, nil
}

// Call performs a single JSON-RPC call. A null result leaves result untouched
// and returns ErrNotFound.
func (r *RPC) Call(ctx context.Context, result any, method string, params ...any) error {
	if params == nil {
		params = []any{}
	}
	out, err := r.post(ctx, rpcReq{JSONRPC: "2.0", ID: r.id.Add(1), Method: method, Params: params})
	if err != nil {
		return err
	}
	var resp rpcResp
	if err := json.Unmarshal(out, &resp); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if resp.Error != nil {
		return fmt.Errorf("%s: %s", method, resp.Error.Message)
	}
	if len(resp.Result) == 0 || string(resp.Result) == "null" {
		return ErrNotFound
	}
	return json.Unmarshal(resp.Result, result)
}

// Batch performs several calls in one request. Per-call errors land in Err.
func (r *RPC) Batch(ctx context.Context, elems []BatchElem) error {
	if len(elems) == 0 {
		return nil
	}
	reqs := make([]rpcReq, len(elems))
	base := r.id.Add(uint64(len(elems)))
	for i, e := range elems {
		p := e.Params
		if p == nil {
			p = []any{}
		}
		reqs[i] = rpcReq{JSONRPC: "2.0", ID: base + uint64(i), Method: e.Method, Params: p}
	}
	out, err := r.post(ctx, reqs)
	if err != nil {
		return err
	}
	var resps []rpcResp
	if err := json.Unmarshal(out, &resps); err != nil {
		return fmt.Errorf("batch: %w", err)
	}
	byID := make(map[uint64]*rpcResp, len(resps))
	for i := range resps {
		byID[resps[i].ID] = &resps[i]
	}
	for i := range elems {
		resp := byID[base+uint64(i)]
		switch {
		case resp == nil:
			elems[i].Err = fmt.Errorf("%s: missing batch response", elems[i].Method)
		case resp.Error != nil:
			elems[i].Err = fmt.Errorf("%s: %s", elems[i].Method, resp.Error.Message)
		case len(resp.Result) == 0 || string(resp.Result) == "null":
			elems[i].Err = ErrNotFound
		default:
			elems[i].Err = json.Unmarshal(resp.Result, elems[i].Result)
		}
	}
	return nil
}

// ErrNotFound is returned when the node has no such object.
var ErrNotFound = fmt.Errorf("not found")
