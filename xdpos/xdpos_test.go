package xdpos

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethpandaops/go-eth2-client/spec/altair"
	"github.com/ethpandaops/go-eth2-client/spec/deneb"
	"github.com/ethpandaops/go-eth2-client/spec/fulu"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	"github.com/holiman/uint256"
)

func TestStateRootRoundTrip(t *testing.T) {
	m := &BlockMeta{Number: 122896, Hash: common.HexToHash("0x0aed2090403a84b86f54ff550c7a1f32b5d163736ca92793669f9a5e72c2a158")}
	n, ok := ParseStateRoot(StateRootFor(m))
	if !ok || n != m.Number {
		t.Fatalf("got %d %v", n, ok)
	}
	if _, ok := ParseStateRoot(phase0.Root(m.Hash)); ok {
		t.Fatal("block hash parsed as state root")
	}
}

func TestSignerIndicesLSBFirst(t *testing.T) {
	// bits 0,1,2,4 set (as in a 4-of-5 PQ QC) and bit 9 in the 2nd byte
	got := signerIndices([]byte{0x17, 0x02}, 10)
	want := []int{0, 1, 2, 4, 9}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	if n := len(signerIndices([]byte{0xff}, 5)); n != 5 {
		t.Fatalf("bits beyond the masternode count must be ignored, got %d", n)
	}
}

func TestDecodeExtraAndRecoverECDSASigners(t *testing.T) {
	info := &blockInfo{Hash: common.HexToHash("0x01"), Round: 41, Number: big.NewInt(2741)}
	enc, err := rlp.EncodeToBytes(&voteForSign{ProposedBlockInfo: info, GapNumber: 2250})
	if err != nil {
		t.Fatal(err)
	}
	hash := crypto.Keccak256(enc)
	var sigs [][]byte
	var addrs []common.Address
	for i := 0; i < 3; i++ {
		k, _ := crypto.GenerateKey()
		sig, err := crypto.Sign(hash, k)
		if err != nil {
			t.Fatal(err)
		}
		sigs = append(sigs, sig)
		addrs = append(addrs, crypto.PubkeyToAddress(k.PublicKey))
	}
	sigs = append(sigs, sigs[0]) // duplicate vote must count once
	body, err := rlp.EncodeToBytes(&extraFieldsV2{Round: 42, QuorumCert: &quorumCert{ProposedBlockInfo: info, Signatures: sigs, GapNumber: 2250}})
	if err != nil {
		t.Fatal(err)
	}
	f, err := decodeExtraV2(append([]byte{2}, body...))
	if err != nil {
		t.Fatal(err)
	}
	if f.Round != 42 || f.QuorumCert.IsPQ() {
		t.Fatalf("round %d pq %v", f.Round, f.QuorumCert.IsPQ())
	}
	got := recoverECDSASigners(f.QuorumCert)
	if len(got) != 3 {
		t.Fatalf("want 3 distinct signers, got %d", len(got))
	}
	for i := range addrs {
		if got[i] != addrs[i] {
			t.Fatalf("signer %d: got %s want %s", i, got[i].Hex(), addrs[i].Hex())
		}
	}
	if _, err := decodeExtraV2([]byte{0xd8, 0x83}); err == nil {
		t.Fatal("V1 vanity accepted as V2 extra")
	}
}

func TestPQQuorumCertOptionalSigners(t *testing.T) {
	info := &blockInfo{Hash: common.HexToHash("0x02"), Round: 1801, Number: big.NewInt(4470)}
	body, _ := rlp.EncodeToBytes(&extraFieldsV2{Round: 1802, QuorumCert: &quorumCert{
		ProposedBlockInfo: info, Signatures: [][]byte{make([]byte, 2420)}, GapNumber: 3150, Signers: []byte{0x1f},
	}})
	f, err := decodeExtraV2(append([]byte{2}, body...))
	if err != nil {
		t.Fatal(err)
	}
	if !f.QuorumCert.IsPQ() || len(signerIndices(f.QuorumCert.Signers, 5)) != 5 {
		t.Fatalf("PQ bitmap not decoded: %x", f.QuorumCert.Signers)
	}
}

func TestV1CheckpointSigners(t *testing.T) {
	a, b := common.HexToAddress("0x1a7f7e2d8a31cd5f29459143f316661bebf038bf"), common.HexToAddress("0x942d2959428b0cd35165b8db9fc9641888764a7b")
	extra := make([]byte, 32)
	extra = append(extra, a[:]...)
	extra = append(extra, b[:]...)
	extra = append(extra, make([]byte, 65)...)
	got := v1CheckpointSigners(extra)
	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("got %v", got)
	}
}

func TestSpecAndSSZ(t *testing.T) {
	spec, err := BuildSpec(20200, 1796591679, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Chain.SlotsPerEpoch != 10 || spec.Chain.SlotsPerHistoricalRoot != 64 || *spec.Chain.FuluForkEpoch != 0 {
		t.Fatalf("unexpected spec: %+v", spec.Chain.ChainSpecPreset)
	}
	if v := ForkVersion(6, 20200); v != (phase0.Version{6, 'X', 0x4e, 0xe8}) {
		t.Fatalf("fork version %x", v)
	}
	b := &Builder{Spec: spec}
	if b.EpochOf(2700) != 270 {
		t.Fatal("epoch mapping")
	}
	// a minimal state with the preset-sized vectors must SSZ round-trip
	st := &fulu.BeaconState{
		Fork:                         &phase0.Fork{},
		LatestBlockHeader:            &phase0.BeaconBlockHeader{},
		BlockRoots:                   make([]phase0.Root, 64),
		StateRoots:                   make([]phase0.Root, 64),
		ETH1Data:                     &phase0.ETH1Data{BlockHash: make([]byte, 32)},
		RANDAOMixes:                  make([]phase0.Root, 64),
		Slashings:                    make([]phase0.Gwei, 64),
		JustificationBits:            []byte{0},
		PreviousJustifiedCheckpoint:  &phase0.Checkpoint{},
		CurrentJustifiedCheckpoint:   &phase0.Checkpoint{},
		FinalizedCheckpoint:          &phase0.Checkpoint{},
		CurrentSyncCommittee:         syncCommitteeOf(32),
		NextSyncCommittee:            syncCommitteeOf(32),
		LatestExecutionPayloadHeader: emptyPayloadHeader(),
		ProposerLookahead:            make([]phase0.ValidatorIndex, 20),
	}
	data, err := spec.DynSsz.MarshalSSZ(st)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	var back fulu.BeaconState
	if err := spec.DynSsz.UnmarshalSSZ(&back, data); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if len(back.ProposerLookahead) != 20 {
		t.Fatalf("lookahead %d", len(back.ProposerLookahead))
	}
}

func syncCommitteeOf(n int) *altair.SyncCommittee {
	return &altair.SyncCommittee{Pubkeys: make([]phase0.BLSPubKey, n)}
}

func emptyPayloadHeader() *deneb.ExecutionPayloadHeader {
	return &deneb.ExecutionPayloadHeader{BaseFeePerGas: uint256.NewInt(0)}
}

func TestBLSPubkeysDistinctAndValid(t *testing.T) {
	a := pubkeyOf(common.HexToAddress("0x01"))
	b := pubkeyOf(common.HexToAddress("0x02"))
	if a == b || a[0]&0x80 == 0 {
		t.Fatalf("pubkeys must be distinct compressed G1 points: %x %x", a[:4], b[:4])
	}
}
