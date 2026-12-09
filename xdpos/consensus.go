package xdpos

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
)

// XDPoS v2 consensus structures (core/types/consensus_v2.go in XDPoSChain).

type blockInfo struct {
	Hash   common.Hash
	Round  uint64
	Number *big.Int
}

type quorumCert struct {
	ProposedBlockInfo *blockInfo
	Signatures        [][]byte
	GapNumber         uint64
	// Signers is the post-quantum signer bitmap (LSB-first per byte) over the
	// masternode list of the certified block's epoch. Absent for ECDSA QCs.
	Signers []byte `rlp:"optional"`
}

type extraFieldsV2 struct {
	Round      uint64
	QuorumCert *quorumCert
}

type voteForSign struct {
	ProposedBlockInfo *blockInfo
	GapNumber         uint64
}

// decodeExtraV2 decodes the V2 extraData: version byte 2 followed by
// rlp([round, qc]).
func decodeExtraV2(extra []byte) (*extraFieldsV2, error) {
	if len(extra) < 2 || extra[0] != 2 {
		return nil, errors.New("not a v2 extra")
	}
	var f extraFieldsV2
	if err := rlp.DecodeBytes(extra[1:], &f); err != nil {
		return nil, fmt.Errorf("decode v2 extra: %w", err)
	}
	return &f, nil
}

// IsPQ reports whether the QC carries post-quantum (ML-DSA etc.) signatures.
func (qc *quorumCert) IsPQ() bool { return len(qc.Signers) > 0 }

// signerIndices returns the masternode-list positions set in a PQ bitmap.
func signerIndices(bitmap []byte, n int) []int {
	out := []int{}
	for i := 0; i < n && i/8 < len(bitmap); i++ {
		if bitmap[i/8]&(1<<(uint(i)%8)) != 0 {
			out = append(out, i)
		}
	}
	return out
}

// recoverECDSASigners recovers the voters of an ECDSA (pre-PQ) QC.
func recoverECDSASigners(qc *quorumCert) []common.Address {
	enc, err := rlp.EncodeToBytes(&voteForSign{ProposedBlockInfo: qc.ProposedBlockInfo, GapNumber: qc.GapNumber})
	if err != nil {
		return nil
	}
	hash := crypto.Keccak256(enc)
	seen := map[common.Address]bool{}
	out := []common.Address{}
	for _, sig := range qc.Signatures {
		if len(sig) != crypto.SignatureLength {
			continue
		}
		pub, err := crypto.SigToPub(hash, sig)
		if err != nil {
			continue
		}
		addr := crypto.PubkeyToAddress(*pub)
		if !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	return out
}

// rawHeader is the subset of eth_getBlockByNumber needed to rebuild an XDC
// header for V1 seal recovery and for the execution payload.
type rawHeader struct {
	ParentHash   common.Hash     `json:"parentHash"`
	UncleHash    common.Hash     `json:"sha3Uncles"`
	Coinbase     common.Address  `json:"miner"`
	Root         common.Hash     `json:"stateRoot"`
	TxHash       common.Hash     `json:"transactionsRoot"`
	ReceiptHash  common.Hash     `json:"receiptsRoot"`
	Bloom        hexutil.Bytes   `json:"logsBloom"`
	Difficulty   *hexutil.Big    `json:"difficulty"`
	Number       *hexutil.Big    `json:"number"`
	GasLimit     hexutil.Uint64  `json:"gasLimit"`
	GasUsed      hexutil.Uint64  `json:"gasUsed"`
	Time         hexutil.Uint64  `json:"timestamp"`
	Extra        hexutil.Bytes   `json:"extraData"`
	MixDigest    common.Hash     `json:"mixHash"`
	Nonce        hexutil.Bytes   `json:"nonce"`
	BaseFee      *hexutil.Big    `json:"baseFeePerGas"`
	Hash         common.Hash     `json:"hash"`
	Transactions json.RawMessage `json:"transactions"`
}

// v1Signer recovers the sealer of an XDPoS V1 block (engine_v1/utils.go sigHash).
func v1Signer(h *rawHeader) (common.Address, error) {
	if len(h.Extra) < crypto.SignatureLength {
		return common.Address{}, errors.New("extra too short")
	}
	var nonce [8]byte
	copy(nonce[:], h.Nonce)
	enc := []any{
		h.ParentHash, h.UncleHash, h.Coinbase, h.Root, h.TxHash, h.ReceiptHash,
		[]byte(h.Bloom), (*big.Int)(h.Difficulty), (*big.Int)(h.Number),
		uint64(h.GasLimit), uint64(h.GasUsed), uint64(h.Time),
		[]byte(h.Extra[:len(h.Extra)-crypto.SignatureLength]), h.MixDigest, nonce,
	}
	if h.BaseFee != nil {
		enc = append(enc, (*big.Int)(h.BaseFee))
	}
	data, err := rlp.EncodeToBytes(enc)
	if err != nil {
		return common.Address{}, err
	}
	pub, err := crypto.SigToPub(crypto.Keccak256(data), h.Extra[len(h.Extra)-crypto.SignatureLength:])
	if err != nil {
		return common.Address{}, err
	}
	return crypto.PubkeyToAddress(*pub), nil
}

// v1CheckpointSigners parses the signer list of a V1 checkpoint (or genesis)
// extraData: 32 bytes vanity, N*20 bytes signers, 65 bytes seal.
func v1CheckpointSigners(extra []byte) []common.Address {
	if len(extra) < 32+65 {
		return nil
	}
	body := extra[32 : len(extra)-65]
	out := make([]common.Address, 0, len(body)/20)
	for i := 0; i+20 <= len(body); i += 20 {
		out = append(out, common.BytesToAddress(body[i:i+20]))
	}
	return out
}
