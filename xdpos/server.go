package xdpos

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/gorilla/mux"
	"github.com/sirupsen/logrus"
)

// Server serves the beacon-node REST API for an XDPoS chain.
type Server struct {
	b       *Builder
	c       *Chain
	log     logrus.FieldLogger
	version string

	subsMu sync.Mutex
	subs   map[chan sseEvent]map[string]bool
}

type sseEvent struct {
	topic string
	data  []byte
}

func NewServer(b *Builder, version string, log logrus.FieldLogger) *Server {
	return &Server{b: b, c: b.Chain, log: log, version: version, subs: map[chan sseEvent]map[string]bool{}}
}

func (s *Server) Router() http.Handler {
	r := mux.NewRouter()
	r.HandleFunc("/eth/v1/node/version", s.nodeVersion)
	r.HandleFunc("/eth/v1/node/syncing", s.nodeSyncing)
	r.HandleFunc("/eth/v1/node/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	r.HandleFunc("/eth/v1/node/identity", s.nodeIdentity)
	r.HandleFunc("/eth/v1/node/peers", s.nodePeers)
	r.HandleFunc("/eth/v1/node/peer_count", s.nodePeerCount)
	r.HandleFunc("/eth/v1/beacon/genesis", s.genesis)
	r.HandleFunc("/eth/v1/config/spec", s.spec)
	r.HandleFunc("/eth/v1/config/fork_schedule", s.forkSchedule)
	r.HandleFunc("/eth/v1/config/deposit_contract", s.depositContract)
	r.HandleFunc("/eth/v1/beacon/headers", s.headers)
	r.HandleFunc("/eth/v1/beacon/headers/{id}", s.header)
	r.HandleFunc("/eth/v2/beacon/blocks/{id}", s.block)
	r.HandleFunc("/eth/v1/beacon/blocks/{id}/root", s.blockRoot)
	r.HandleFunc("/eth/v1/beacon/blob_sidecars/{id}", s.emptyList)
	r.HandleFunc("/eth/v1/beacon/blobs/{id}", s.emptyList)
	r.HandleFunc("/eth/v2/debug/beacon/states/{id}", s.state)
	r.HandleFunc("/eth/v1/beacon/states/{id}/root", s.stateRoot)
	r.HandleFunc("/eth/v1/beacon/states/{id}/fork", s.stateFork)
	r.HandleFunc("/eth/v1/beacon/states/{id}/finality_checkpoints", s.finality)
	r.HandleFunc("/eth/v1/events", s.events)
	r.HandleFunc("/xdpos/registry", s.registry)
	r.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.log.Debugf("unsupported: %s %s", req.Method, req.URL.String())
		apiError(w, 404, "not supported by the xdpos adapter")
	})
	return r
}

// ---- helpers ----

func apiError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func u64(v uint64) string { return strconv.FormatUint(v, 10) }

func (s *Server) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		apiError(w, 404, "not found")
		return
	}
	s.log.Debugf("request failed: %v", err)
	apiError(w, 500, err.Error())
}

func parseRoot(id string) (common.Hash, bool) {
	if !strings.HasPrefix(id, "0x") || len(id) != 66 {
		return common.Hash{}, false
	}
	b, err := hex.DecodeString(id[2:])
	if err != nil {
		return common.Hash{}, false
	}
	return common.BytesToHash(b), true
}

// finalizedMeta is the latest block XDPoS marked committed.
func (s *Server) finalizedMeta(ctx context.Context) *BlockMeta {
	return s.b.FinalizedMeta(ctx)
}

// resolveBlock maps a block id (head|genesis|finalized|justified|slot|root) to a block.
func (s *Server) resolveBlock(ctx context.Context, id string) (*BlockMeta, error) {
	switch id {
	case "head":
		return s.c.Head(), nil
	case "genesis":
		return s.c.Genesis, nil
	case "finalized":
		return s.finalizedMeta(ctx), nil
	case "justified":
		head := s.c.Head()
		if head.Number == 0 {
			return head, nil
		}
		return s.c.Meta(ctx, head.Number-1)
	}
	if h, ok := parseRoot(id); ok {
		if n, isState := ParseStateRoot(phase0.Root(h)); isState {
			return s.c.Meta(ctx, n)
		}
		return s.c.MetaByHash(ctx, h)
	}
	slot, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid block id %q", id)
	}
	m, err := s.c.BlockAtSlot(ctx, slot)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, ErrNotFound
	}
	return m, nil
}

// resolveState is like resolveBlock, but a slot without a block resolves to
// the latest block before it.
func (s *Server) resolveState(ctx context.Context, id string) (*BlockMeta, error) {
	if slot, err := strconv.ParseUint(id, 10, 64); err == nil {
		return s.c.BlockAtOrBeforeSlot(ctx, slot)
	}
	return s.resolveBlock(ctx, id)
}

func (s *Server) isFinalized(ctx context.Context, m *BlockMeta) bool {
	return m.Number <= s.finalizedMeta(ctx).Number
}

// writeVersioned answers a fork-versioned object as SSZ when the client accepts
// it (dora's default; go-eth2-client's agnostic JSON decoders expect a bare
// object), else as a JSON envelope.
func (s *Server) writeVersioned(w http.ResponseWriter, r *http.Request, m *BlockMeta, obj any) {
	w.Header().Set("Eth-Consensus-Version", "fulu")
	finalized := s.isFinalized(r.Context(), m)
	w.Header().Set("Eth-Execution-Optimistic", "false")
	w.Header().Set("Eth-Finalized", strconv.FormatBool(finalized))
	if strings.Contains(r.Header.Get("Accept"), "application/octet-stream") {
		data, err := s.b.Spec.DynSsz.MarshalSSZ(obj)
		if err != nil {
			s.fail(w, fmt.Errorf("ssz: %w", err))
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
		return
	}
	writeJSON(w, map[string]any{"version": "fulu", "execution_optimistic": false, "finalized": finalized, "data": obj})
}

// ---- node ----

func (s *Server) nodeVersion(w http.ResponseWriter, r *http.Request) {
	var cv string
	_ = s.c.rpc.Call(r.Context(), &cv, "web3_clientVersion")
	writeJSON(w, map[string]any{"data": map[string]any{"version": fmt.Sprintf("%s (%s)", s.version, cv)}})
}

func (s *Server) nodeSyncing(w http.ResponseWriter, r *http.Request) {
	head := s.c.Head()
	writeJSON(w, map[string]any{"data": map[string]any{
		"head_slot": u64(head.Slot), "sync_distance": "0",
		"is_syncing": false, "is_optimistic": false, "el_offline": false,
	}})
}

func (s *Server) nodeIdentity(w http.ResponseWriter, r *http.Request) {
	var info struct {
		ID    string `json:"id"`
		Enode string `json:"enode"`
	}
	_ = s.c.rpc.Call(r.Context(), &info, "admin_nodeInfo")
	peerID := "xdpos-" + info.ID
	if len(peerID) > 22 {
		peerID = peerID[:22]
	}
	writeJSON(w, map[string]any{"data": map[string]any{
		"peer_id": peerID, "enr": info.Enode,
		"p2p_addresses": []string{}, "discovery_addresses": []string{},
		"metadata": map[string]any{"seq_number": "0", "attnets": "0x0000000000000000", "syncnets": "0x00"},
	}})
}

type xdcPeer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enode   string `json:"enode"`
	Network struct {
		RemoteAddress string `json:"remoteAddress"`
		Inbound       bool   `json:"inbound"`
	} `json:"network"`
}

func (s *Server) xdcPeers(ctx context.Context) []xdcPeer {
	var peers []xdcPeer
	_ = s.c.rpc.Call(ctx, &peers, "admin_peers")
	return peers
}

func (s *Server) nodePeers(w http.ResponseWriter, r *http.Request) {
	peers := s.xdcPeers(r.Context())
	out := make([]map[string]any, 0, len(peers))
	for _, p := range peers {
		dir := "outbound"
		if p.Network.Inbound {
			dir = "inbound"
		}
		id := p.ID
		if len(id) > 16 {
			id = id[:16]
		}
		out = append(out, map[string]any{
			"peer_id": "xdpos-" + id, "enr": p.Enode, "last_seen_p2p_address": p.Network.RemoteAddress,
			"state": "connected", "direction": dir, "agent": p.Name,
		})
	}
	writeJSON(w, map[string]any{"data": out, "meta": map[string]any{"count": len(out)}})
}

func (s *Server) nodePeerCount(w http.ResponseWriter, r *http.Request) {
	n := len(s.xdcPeers(r.Context()))
	writeJSON(w, map[string]any{"data": map[string]any{
		"disconnected": "0", "connecting": "0", "connected": u64(uint64(n)), "disconnecting": "0",
	}})
}

// ---- config ----

func (s *Server) genesis(w http.ResponseWriter, r *http.Request) {
	gfv := ForkVersion(0, s.c.Cfg.ChainID)
	writeJSON(w, map[string]any{"data": map[string]any{
		"genesis_time":            u64(s.c.BeaconGenesisTime),
		"genesis_validators_root": s.c.Genesis.Hash.Hex(),
		"genesis_fork_version":    fmt.Sprintf("%#x", gfv[:]),
	}})
}

func (s *Server) spec(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"data": s.b.Spec.Values})
}

func (s *Server) forkSchedule(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	prev := ForkVersion(0, s.c.Cfg.ChainID)
	for f := byte(0); f <= 6; f++ {
		cur := ForkVersion(f, s.c.Cfg.ChainID)
		out = append(out, map[string]any{
			"previous_version": fmt.Sprintf("%#x", prev[:]), "current_version": fmt.Sprintf("%#x", cur[:]), "epoch": "0",
		})
		prev = cur
	}
	writeJSON(w, map[string]any{"data": out})
}

func (s *Server) depositContract(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"data": map[string]any{
		"chain_id": u64(s.c.Cfg.ChainID), "address": "0x0000000000000000000000000000000000000088",
	}})
}

func (s *Server) emptyList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"data": []any{}})
}

// ---- blocks ----

func (s *Server) headerData(ctx context.Context, m *BlockMeta) (map[string]any, error) {
	bb, err := s.b.Block(ctx, m.Number)
	if err != nil {
		return nil, err
	}
	h, err := s.b.Header(bb)
	if err != nil {
		return nil, err
	}
	return map[string]any{"root": m.Hash.Hex(), "canonical": true, "header": h}, nil
}

func (s *Server) header(w http.ResponseWriter, r *http.Request) {
	m, err := s.resolveBlock(r.Context(), mux.Vars(r)["id"])
	if err != nil {
		s.fail(w, err)
		return
	}
	d, err := s.headerData(r.Context(), m)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"execution_optimistic": false, "finalized": s.isFinalized(r.Context(), m), "data": d})
}

func (s *Server) headers(w http.ResponseWriter, r *http.Request) {
	id := "head"
	if slot := r.URL.Query().Get("slot"); slot != "" {
		id = slot
	}
	out := []any{}
	m, err := s.resolveBlock(r.Context(), id)
	if err == nil {
		if d, err := s.headerData(r.Context(), m); err == nil {
			out = append(out, d)
		}
	} else if !errors.Is(err, ErrNotFound) {
		s.fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"execution_optimistic": false, "finalized": false, "data": out})
}

func (s *Server) block(w http.ResponseWriter, r *http.Request) {
	m, err := s.resolveBlock(r.Context(), mux.Vars(r)["id"])
	if err != nil {
		s.fail(w, err)
		return
	}
	bb, err := s.b.Block(r.Context(), m.Number)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.writeVersioned(w, r, m, bb.Block)
}

func (s *Server) blockRoot(w http.ResponseWriter, r *http.Request) {
	m, err := s.resolveBlock(r.Context(), mux.Vars(r)["id"])
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"execution_optimistic": false, "finalized": s.isFinalized(r.Context(), m),
		"data": map[string]any{"root": m.Hash.Hex()}})
}

// ---- states ----

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	m, err := s.resolveState(r.Context(), mux.Vars(r)["id"])
	if err != nil {
		s.fail(w, err)
		return
	}
	st, err := s.b.State(r.Context(), m.Number)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.writeVersioned(w, r, m, st)
}

func (s *Server) stateRoot(w http.ResponseWriter, r *http.Request) {
	m, err := s.resolveState(r.Context(), mux.Vars(r)["id"])
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, map[string]any{"execution_optimistic": false, "finalized": s.isFinalized(r.Context(), m),
		"data": map[string]any{"root": StateRootFor(m)}})
}

func (s *Server) stateFork(w http.ResponseWriter, r *http.Request) {
	v := ForkVersion(6, s.c.Cfg.ChainID)
	writeJSON(w, map[string]any{"execution_optimistic": false, "finalized": false, "data": &phase0.Fork{
		PreviousVersion: v, CurrentVersion: v, Epoch: 0,
	}})
}

func (s *Server) finality(w http.ResponseWriter, r *http.Request) {
	m, err := s.resolveState(r.Context(), mux.Vars(r)["id"])
	if err != nil {
		s.fail(w, err)
		return
	}
	prev, cur, fin := s.b.Finality(r.Context(), m)
	writeJSON(w, map[string]any{"execution_optimistic": false, "finalized": false, "data": map[string]any{
		"previous_justified": prev, "current_justified": cur, "finalized": fin,
	}})
}

func (s *Server) registry(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"data": s.c.Registry.All()})
}

// ---- events ----

var supportedTopics = map[string]bool{"block": true, "head": true, "finalized_checkpoint": true, "chain_reorg": true}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	topics := map[string]bool{}
	for _, t := range r.URL.Query()["topics"] {
		for _, tt := range strings.Split(t, ",") {
			if tt = strings.TrimSpace(tt); tt == "" {
				continue
			}
			if !supportedTopics[tt] {
				apiError(w, 400, "unsupported topic: "+tt)
				return
			}
			topics[tt] = true
		}
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		apiError(w, 500, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(200)
	flusher.Flush()

	ch := make(chan sseEvent, 256)
	s.subsMu.Lock()
	s.subs[ch] = topics
	s.subsMu.Unlock()
	defer func() {
		s.subsMu.Lock()
		delete(s.subs, ch)
		s.subsMu.Unlock()
	}()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		case ev := <-ch:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.topic, ev.data)
			flusher.Flush()
		}
	}
}

func (s *Server) publish(topic string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	for ch, topics := range s.subs {
		if len(topics) > 0 && !topics[topic] {
			continue
		}
		select {
		case ch <- sseEvent{topic: topic, data: data}:
		default: // slow consumer: drop
		}
	}
}

// dependentRoot is the block root at the last slot before epoch.
func (s *Server) dependentRoot(ctx context.Context, epoch uint64) string {
	S := s.b.Spec.SlotsPerEpoch
	if epoch == 0 {
		return s.c.Genesis.Hash.Hex()
	}
	if m, err := s.c.BlockAtOrBeforeSlot(ctx, epoch*S-1); err == nil && m != nil {
		return m.Hash.Hex()
	}
	return s.c.Genesis.Hash.Hex()
}

// RunHeadPoller follows the XDC head and publishes beacon events.
func (s *Server) RunHeadPoller(ctx context.Context, interval time.Duration) {
	last := s.c.Head()
	lastFinEpoch := uint64(0)
	S := s.b.Spec.SlotsPerEpoch
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.c.AdvanceReplay(ctx)
		head, err := s.c.RefreshHead(ctx)
		if err != nil {
			s.log.Warnf("head poll: %v", err)
			continue
		}
		if head.Hash == last.Hash {
			continue
		}
		start := last.Number + 1
		if head.Number < start || head.Number-start > 64 {
			start = head.Number // reorg or large jump: announce the tip only
		}
		for n := start; n <= head.Number; n++ {
			m, err := s.c.Meta(ctx, n)
			if err != nil {
				break
			}
			s.publish("block", map[string]any{"slot": u64(m.Slot), "block": m.Hash.Hex(), "execution_optimistic": false})
		}
		epoch := head.Slot / S
		s.publish("head", map[string]any{
			"slot": u64(head.Slot), "block": head.Hash.Hex(), "state": fmt.Sprintf("%#x", StateRootFor(head)),
			"epoch_transition":             head.Slot/S != last.Slot/S,
			"previous_duty_dependent_root": s.dependentRoot(ctx, epoch-min(epoch, 1)),
			"current_duty_dependent_root":  s.dependentRoot(ctx, epoch),
			"execution_optimistic":         false,
		})
		_, _, fin := s.b.Finality(ctx, head)
		if uint64(fin.Epoch) > lastFinEpoch {
			lastFinEpoch = uint64(fin.Epoch)
			var stateRoot string
			if fm, err := s.c.MetaByHash(ctx, common.Hash(fin.Root)); err == nil {
				stateRoot = fmt.Sprintf("%#x", StateRootFor(fm))
			}
			s.publish("finalized_checkpoint", map[string]any{
				"block": fmt.Sprintf("%#x", fin.Root[:]), "state": stateRoot,
				"epoch": u64(uint64(fin.Epoch)), "execution_optimistic": false,
			})
		}
		last = head
		s.c.Registry.Save()
	}
}
