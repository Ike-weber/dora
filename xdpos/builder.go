package xdpos

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"sync"

	bitfield "github.com/OffchainLabs/go-bitfield"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethpandaops/dora/indexer/beacon/duties"
	"github.com/ethpandaops/go-eth2-client/spec/altair"
	"github.com/ethpandaops/go-eth2-client/spec/bellatrix"
	"github.com/ethpandaops/go-eth2-client/spec/capella"
	"github.com/ethpandaops/go-eth2-client/spec/deneb"
	"github.com/ethpandaops/go-eth2-client/spec/electra"
	"github.com/ethpandaops/go-eth2-client/spec/fulu"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"
	blsu "github.com/protolambda/bls12-381-util"
	"github.com/sirupsen/logrus"
)

// stateRootMagic marks synthetic state roots: "XDPS" | number (8 bytes BE) | hash[:20].
// The root is not a hash tree root; it lets a state be found again from the
// header without keeping an index (dora falls back to the API on mismatch).
var stateRootMagic = [4]byte{'X', 'D', 'P', 'S'}

func StateRootFor(m *BlockMeta) phase0.Root {
	var r phase0.Root
	copy(r[0:4], stateRootMagic[:])
	binary.BigEndian.PutUint64(r[4:12], m.Number)
	copy(r[12:32], m.Hash[:20])
	return r
}

// ParseStateRoot extracts the block number from a synthetic state root.
func ParseStateRoot(r phase0.Root) (uint64, bool) {
	if [4]byte(r[0:4]) != stateRootMagic {
		return 0, false
	}
	return binary.BigEndian.Uint64(r[4:12]), true
}

// Built is one synthesized beacon block plus the data derived on the way.
type Built struct {
	Meta    *BlockMeta
	Block   *electra.SignedBeaconBlock
	Root    phase0.Root
	Signers []common.Address // QC voters for the parent (V2)
	QCPQ    bool
}

// Builder turns XDC blocks into Fulu beacon blocks / states.
type Builder struct {
	Chain *Chain
	Spec  *Spec
	log   logrus.FieldLogger

	blocks     *lru.Cache[uint64, *Built]
	committees *lru.Cache[uint64, [][][]duties.ActiveIndiceIndex]

	// FinalityLagEpochs delays the reported beacon finality behind the XDPoS
	// commit. XDPoS commits within ~3 rounds, but dora only builds its
	// validator set from epochs that are not yet finalized when processed.
	FinalityLagEpochs uint64
}

// FinalizedMeta is the block the adapter reports as finalized: the latest
// XDPoS-committed block, moved back by the finality lag.
func (b *Builder) FinalizedMeta(ctx context.Context) *BlockMeta {
	c := b.Chain.LatestCommitted(ctx)
	return b.lagged(ctx, c)
}

func (b *Builder) lagged(ctx context.Context, m *BlockMeta) *BlockMeta {
	lag := b.FinalityLagEpochs * b.Spec.SlotsPerEpoch
	if lag == 0 {
		return m
	}
	if m.Slot <= lag {
		return b.Chain.Genesis
	}
	if l, err := b.Chain.BlockAtOrBeforeSlot(ctx, m.Slot-lag); err == nil && l != nil {
		return l
	}
	return b.Chain.Genesis
}

func NewBuilder(chain *Chain, spec *Spec, log logrus.FieldLogger) *Builder {
	b := &Builder{Chain: chain, Spec: spec, log: log}
	b.blocks, _ = lru.New[uint64, *Built](4096)
	b.committees, _ = lru.New[uint64, [][][]duties.ActiveIndiceIndex](1024)
	return b
}

func (b *Builder) EpochOf(slot uint64) phase0.Epoch { return phase0.Epoch(slot / b.Spec.SlotsPerEpoch) }

var (
	pubkeyMu    sync.Mutex
	pubkeyCache = map[common.Address]*blsu.Pubkey{}
)

// blsPubkeyOf derives a deterministic, valid BLS12-381 public key for a
// masternode (secret = sha256("xdpos-validator" | address), reduced below the
// curve order). It only exists so dora can aggregate sync-committee keys;
// XDPoS itself signs with secp256k1 / ML-DSA. The address is carried in the
// withdrawal credentials instead.
func blsPubkeyOf(addr common.Address) *blsu.Pubkey {
	pubkeyMu.Lock()
	defer pubkeyMu.Unlock()
	if pk, ok := pubkeyCache[addr]; ok {
		return pk
	}
	seed := sha256.Sum256(append([]byte("xdpos-validator"), addr[:]...))
	seed[0] &= 0x3f // < curve order r (0x73ed...)
	if seed == [32]byte{} {
		seed[31] = 1
	}
	var sk blsu.SecretKey
	if err := sk.Deserialize(&seed); err != nil {
		panic(err)
	}
	pk, err := blsu.SkToPk(&sk)
	if err != nil {
		panic(err)
	}
	pubkeyCache[addr] = pk
	return pk
}

func pubkeyOf(addr common.Address) phase0.BLSPubKey {
	return phase0.BLSPubKey(blsPubkeyOf(addr).Serialize())
}

func credentialsOf(addr common.Address) []byte {
	c := make([]byte, 32)
	c[0] = 0x02 // compounding: effective balance up to MAX_EFFECTIVE_BALANCE_ELECTRA
	copy(c[12:], addr[:])
	return c
}

func (b *Builder) activationEpoch(v ValidatorEntry) phase0.Epoch {
	return b.EpochOf(v.FirstSlot)
}

// activeIndices returns validator indices active at epoch, in index order.
func (b *Builder) activeIndices(epoch phase0.Epoch) []uint64 {
	all := b.Chain.Registry.All()
	out := make([]uint64, 0, len(all))
	for i, v := range all {
		if b.activationEpoch(v) <= epoch {
			out = append(out, uint64(i))
		}
	}
	return out
}

// Committee returns the validator indices of the (single) committee of slot,
// computed exactly as dora computes it (indexer/beacon/duties).
func (b *Builder) Committee(slot uint64) ([]uint64, error) {
	epoch := b.EpochOf(slot)
	active := b.activeIndices(epoch)
	duty, ok := b.committees.Get(uint64(epoch))
	if !ok {
		mixes := make([]phase0.Root, b.Spec.Chain.EpochsPerHistoricalVector)
		st := &duties.BeaconState{
			GetRandaoMixes:      func() []phase0.Root { return mixes },
			GetActiveCount:      func() uint64 { return uint64(len(active)) },
			GetEffectiveBalance: func(duties.ActiveIndiceIndex) phase0.Gwei { return 0 },
		}
		var err error
		duty, err = duties.GetAttesterDuties(b.Spec.Chain, st, epoch)
		if err != nil {
			return nil, err
		}
		b.committees.Add(uint64(epoch), duty)
	}
	si := slot % b.Spec.SlotsPerEpoch
	if int(si) >= len(duty) || len(duty[si]) == 0 {
		return nil, nil
	}
	out := make([]uint64, len(duty[si][0]))
	for i, ai := range duty[si][0] {
		out[i] = active[ai]
	}
	return out, nil
}

// qcSigners returns the voters of the QC carried in a V2 block's extra data.
func (b *Builder) qcSigners(ctx context.Context, f *extraFieldsV2) ([]common.Address, bool, error) {
	qc := f.QuorumCert
	if qc == nil || qc.ProposedBlockInfo == nil {
		return nil, false, nil
	}
	if !qc.IsPQ() {
		return recoverECDSASigners(qc), false, nil
	}
	mn, err := b.Chain.MasternodesForSlot(ctx, b.Chain.SlotOfRound(qc.ProposedBlockInfo.Round))
	if err != nil {
		return nil, true, err
	}
	out := []common.Address{}
	for _, i := range signerIndices(qc.Signers, len(mn.Masternodes)) {
		out = append(out, mn.Masternodes[i])
	}
	return out, true, nil
}

// checkpointFor returns the checkpoint of the epoch containing slot.
func (b *Builder) checkpointFor(ctx context.Context, slot uint64) *phase0.Checkpoint {
	epoch := b.EpochOf(slot)
	cp := &phase0.Checkpoint{Epoch: epoch}
	if m, err := b.Chain.BlockAtOrBeforeSlot(ctx, uint64(epoch)*b.Spec.SlotsPerEpoch); err == nil && m != nil {
		cp.Root = phase0.Root(m.Hash)
	}
	return cp
}

// Block builds (or returns cached) the beacon block for an XDC block number.
func (b *Builder) Block(ctx context.Context, number uint64) (*Built, error) {
	meta, err := b.Chain.Meta(ctx, number)
	if err != nil {
		return nil, err
	}
	if c, ok := b.blocks.Get(number); ok && c.Meta.Hash == meta.Hash {
		return c, nil
	}
	raw, err := b.Chain.FetchBlock(ctx, number)
	if err != nil {
		return nil, err
	}
	if raw.Hash != meta.Hash {
		return nil, fmt.Errorf("block %d changed during build (reorg)", number)
	}
	built := &Built{Meta: meta, Root: phase0.Root(meta.Hash)}
	reg := b.Chain.Registry

	proposer := uint64(0)
	if meta.Proposer != (common.Address{}) {
		proposer = reg.Index(meta.Proposer, number, meta.Slot)
	}

	body := &electra.BeaconBlockBody{
		ETH1Data: &phase0.ETH1Data{
			DepositCount: uint64(reg.Len()),
			BlockHash:    meta.Hash[:],
		},
		ProposerSlashings:     []*phase0.ProposerSlashing{},
		AttesterSlashings:     []*electra.AttesterSlashing{},
		Attestations:          []*electra.Attestation{},
		Deposits:              []*phase0.Deposit{},
		VoluntaryExits:        []*phase0.SignedVoluntaryExit{},
		BLSToExecutionChanges: []*capella.SignedBLSToExecutionChange{},
		BlobKZGCommitments:    []deneb.KZGCommitment{},
		ExecutionRequests: &electra.ExecutionRequests{
			Deposits:       []*electra.DepositRequest{},
			Withdrawals:    []*electra.WithdrawalRequest{},
			Consolidations: []*electra.ConsolidationRequest{},
		},
	}
	syncBits := bitfield.NewBitvector512()[:b.Spec.Chain.SyncCommitteeSize/8]
	body.SyncAggregate = &altair.SyncAggregate{SyncCommitteeBits: syncBits}
	body.SyncAggregate.SyncCommitteeSignature[0] = 0xc0 // point at infinity

	graffiti := "XDPoS v1"
	if number > b.Chain.Cfg.SwitchBlock {
		f, err := decodeExtraV2(raw.Extra)
		if err != nil {
			b.log.Debugf("block %d: %v", number, err)
		} else {
			signers, pq, err := b.qcSigners(ctx, f)
			if err != nil {
				b.log.Debugf("block %d: qc signers: %v", number, err)
			}
			built.Signers, built.QCPQ = signers, pq
			mn, _ := b.Chain.MasternodesForSlot(ctx, meta.Slot)
			n := 0
			if mn != nil {
				n = len(mn.Masternodes)
			}
			kind := "ECDSA"
			if pq {
				kind = "PQ"
			}
			graffiti = fmt.Sprintf("XDPoS r%d QC %d/%d %s", f.Round, len(signers), n, kind)
			if att := b.attestationFor(ctx, f, signers); att != nil {
				body.Attestations = append(body.Attestations, att)
			}
			b.fillSyncBits(syncBits, signers)
		}
	}
	copy(body.Graffiti[:], graffiti)

	payload, err := b.payload(raw, meta)
	if err != nil {
		return nil, err
	}
	body.ExecutionPayload = payload

	built.Block = &electra.SignedBeaconBlock{
		Message: &electra.BeaconBlock{
			Slot:          phase0.Slot(meta.Slot),
			ProposerIndex: phase0.ValidatorIndex(proposer),
			ParentRoot:    phase0.Root(meta.ParentHash),
			StateRoot:     StateRootFor(meta),
			Body:          body,
		},
	}
	b.blocks.Add(number, built)
	return built, nil
}

// Header returns the block header of a built block.
func (b *Builder) Header(bb *Built) (*phase0.SignedBeaconBlockHeader, error) {
	bodyRoot, err := b.Spec.DynSsz.HashTreeRoot(bb.Block.Message.Body)
	if err != nil {
		return nil, err
	}
	msg := bb.Block.Message
	return &phase0.SignedBeaconBlockHeader{
		Message: &phase0.BeaconBlockHeader{
			Slot:          msg.Slot,
			ProposerIndex: msg.ProposerIndex,
			ParentRoot:    msg.ParentRoot,
			StateRoot:     msg.StateRoot,
			BodyRoot:      bodyRoot,
		},
	}, nil
}

// attestationFor turns the QC in a block into an attestation for the certified
// block, with one bit per committee member that signed.
func (b *Builder) attestationFor(ctx context.Context, f *extraFieldsV2, signers []common.Address) *electra.Attestation {
	qc := f.QuorumCert
	if qc == nil || qc.ProposedBlockInfo == nil || qc.ProposedBlockInfo.Number == nil {
		return nil
	}
	pNum := qc.ProposedBlockInfo.Number.Uint64()
	if pNum <= b.Chain.Cfg.SwitchBlock {
		return nil // the switch block's QC certifies a V1 block
	}
	pSlot := b.Chain.SlotOfRound(qc.ProposedBlockInfo.Round)
	committee, err := b.Committee(pSlot)
	if err != nil || len(committee) == 0 {
		return nil
	}
	signed := map[uint64]bool{}
	for _, a := range signers {
		if i, ok := b.Chain.Registry.Lookup(a); ok {
			signed[i] = true
		}
	}
	bits := bitfield.NewBitlist(uint64(len(committee)))
	for pos, vi := range committee {
		if signed[vi] {
			bits.SetBitAt(uint64(pos), true)
		}
	}
	committeeBits := bitfield.NewBitvector64()
	committeeBits.SetBitAt(0, true)

	source := &phase0.Checkpoint{}
	if pm, err := b.Chain.Meta(ctx, pNum); err == nil && pm.Number > 0 {
		if gp, err := b.Chain.Meta(ctx, pm.Number-1); err == nil {
			source = b.checkpointFor(ctx, gp.Slot)
		}
	}
	att := &electra.Attestation{
		AggregationBits: bits,
		Data: &phase0.AttestationData{
			Slot:            phase0.Slot(pSlot),
			Index:           0,
			BeaconBlockRoot: phase0.Root(qc.ProposedBlockInfo.Hash),
			Source:          source,
			Target:          b.checkpointFor(ctx, pSlot),
		},
		CommitteeBits: committeeBits,
	}
	att.Signature[0] = 0xc0
	return att
}

// syncCommittee is every registered validator, cycled to SYNC_COMMITTEE_SIZE.
func (b *Builder) syncCommittee() []common.Address {
	all := b.Chain.Registry.All()
	size := int(b.Spec.Chain.SyncCommitteeSize)
	out := make([]common.Address, size)
	for i := 0; i < size && len(all) > 0; i++ {
		out[i] = all[i%len(all)].Address
	}
	return out
}

func (b *Builder) fillSyncBits(bits []byte, signers []common.Address) {
	set := map[common.Address]bool{}
	for _, a := range signers {
		set[a] = true
	}
	for i, a := range b.syncCommittee() {
		if set[a] && i/8 < len(bits) {
			bits[i/8] |= 1 << (uint(i) % 8)
		}
	}
}

// payload converts the XDC block into an execution payload.
func (b *Builder) payload(raw *rawHeader, meta *BlockMeta) (*deneb.ExecutionPayload, error) {
	var txObjs []json.RawMessage
	if len(raw.Transactions) > 0 {
		if err := json.Unmarshal(raw.Transactions, &txObjs); err != nil {
			return nil, fmt.Errorf("transactions: %w", err)
		}
	}
	txs := make([]bellatrix.Transaction, 0, len(txObjs))
	for _, obj := range txObjs {
		var tx types.Transaction
		if err := tx.UnmarshalJSON(obj); err != nil {
			b.log.Debugf("block %d: skip undecodable tx: %v", meta.Number, err)
			continue
		}
		enc, err := tx.MarshalBinary()
		if err != nil {
			continue
		}
		txs = append(txs, enc)
	}
	p := &deneb.ExecutionPayload{
		ParentHash:    phase0.Hash32(raw.ParentHash),
		FeeRecipient:  bellatrix.ExecutionAddress(meta.Proposer),
		StateRoot:     phase0.Root(raw.Root),
		ReceiptsRoot:  phase0.Root(raw.ReceiptHash),
		PrevRandao:    raw.MixDigest,
		BlockNumber:   meta.Number,
		GasLimit:      uint64(raw.GasLimit),
		GasUsed:       uint64(raw.GasUsed),
		Timestamp:     uint64(raw.Time),
		BaseFeePerGas: uint256.NewInt(0),
		BlockHash:     phase0.Hash32(raw.Hash),
		Transactions:  txs,
		Withdrawals:   []*capella.Withdrawal{},
	}
	copy(p.LogsBloom[:], raw.Bloom)
	if raw.BaseFee != nil {
		p.BaseFeePerGas, _ = uint256.FromBig((*big.Int)(raw.BaseFee))
	}
	// extraData is ~12 KB of QC signatures in the PQ era; keep a 32-byte summary
	extra := raw.Extra
	if len(extra) > 32 {
		extra = extra[:32]
	}
	p.ExtraData = append([]byte{}, extra...)
	return p, nil
}

func (b *Builder) payloadHeader(p *deneb.ExecutionPayload) (*deneb.ExecutionPayloadHeader, error) {
	txRoot, err := b.Spec.DynSsz.HashTreeRoot(&struct {
		Transactions []bellatrix.Transaction `dynssz-max:"MAX_TRANSACTIONS_PER_PAYLOAD,MAX_BYTES_PER_TRANSACTION" ssz-max:"1048576,1073741824" ssz-size:"?,?"`
	}{p.Transactions})
	if err != nil {
		return nil, err
	}
	wdRoot, err := b.Spec.DynSsz.HashTreeRoot(&struct {
		Withdrawals []*capella.Withdrawal `dynssz-max:"MAX_WITHDRAWALS_PER_PAYLOAD" ssz-max:"16"`
	}{p.Withdrawals})
	if err != nil {
		return nil, err
	}
	return &deneb.ExecutionPayloadHeader{
		TransactionsRoot: phase0.Root(txRoot), WithdrawalsRoot: phase0.Root(wdRoot),
		ParentHash: p.ParentHash, FeeRecipient: p.FeeRecipient, StateRoot: p.StateRoot,
		ReceiptsRoot: p.ReceiptsRoot, LogsBloom: p.LogsBloom, PrevRandao: p.PrevRandao,
		BlockNumber: p.BlockNumber, GasLimit: p.GasLimit, GasUsed: p.GasUsed, Timestamp: p.Timestamp,
		ExtraData: p.ExtraData, BaseFeePerGas: p.BaseFeePerGas, BlockHash: p.BlockHash,
	}, nil
}

// Finality returns (previous justified, current justified, finalized) as of a block.
// XDPoS: the QC in block n justifies its parent; the 3-chain rule commits the
// grandparent of the certified block.
func (b *Builder) Finality(ctx context.Context, meta *BlockMeta) (*phase0.Checkpoint, *phase0.Checkpoint, *phase0.Checkpoint) {
	genesis := &phase0.Checkpoint{Root: phase0.Root(b.Chain.Genesis.Hash)}
	if meta.Number <= b.Chain.Cfg.SwitchBlock {
		cp := meta.Number - meta.Number%b.Chain.Cfg.Epoch
		if m, err := b.Chain.Meta(ctx, cp); err == nil && cp > 0 {
			f := b.checkpointFor(ctx, m.Slot)
			return f, f, f
		}
		return genesis, genesis, genesis
	}
	at := func(n uint64) *phase0.Checkpoint {
		if m, err := b.Chain.Meta(ctx, n); err == nil {
			return b.checkpointFor(ctx, m.Slot)
		}
		return genesis
	}
	sub := func(n, d uint64) uint64 {
		if n > d {
			return n - d
		}
		return 0
	}
	just := at(sub(meta.Number, 1))
	finNum := sub(meta.Number, 3)
	if c := b.Chain.LatestCommitted(ctx); c.Number < finNum {
		finNum = c.Number // near a stalled tip use the node's own commit flag
	}
	finMeta, err := b.Chain.Meta(ctx, finNum)
	if err != nil {
		return genesis, just, genesis
	}
	fin := b.checkpointFor(ctx, b.lagged(ctx, finMeta).Slot)
	if fin.Epoch == 0 {
		fin.Root = genesis.Root
	}
	return fin, just, fin
}

// State builds the post-state of an XDC block.
func (b *Builder) State(ctx context.Context, number uint64) (*fulu.BeaconState, error) {
	bb, err := b.Block(ctx, number)
	if err != nil {
		return nil, err
	}
	meta := bb.Meta
	spec := b.Spec.Chain
	S := b.Spec.SlotsPerEpoch
	epoch := b.EpochOf(meta.Slot)

	header, err := b.Header(bb)
	if err != nil {
		return nil, err
	}
	latest := *header.Message
	latest.StateRoot = phase0.Root{} // per spec, filled at the next slot

	all := b.Chain.Registry.All()
	validators := make([]*phase0.Validator, len(all))
	balances := make([]phase0.Gwei, len(all))
	prevPart := make([]altair.ParticipationFlags, len(all))
	curPart := make([]altair.ParticipationFlags, len(all))
	inactivity := make([]uint64, len(all))
	signed := map[common.Address]bool{}
	for _, a := range bb.Signers {
		signed[a] = true
	}
	for i, v := range all {
		capWei := b.Chain.CandidateCap(ctx, v.Address, number)
		bal := new(big.Int).Div(capWei, big.NewInt(1e9)).Uint64()
		eff := bal - bal%spec.EffectiveBalanceIncrement
		if eff > spec.MaxEffectiveBalanceElectra {
			eff = spec.MaxEffectiveBalanceElectra
		}
		act := b.activationEpoch(v)
		validators[i] = &phase0.Validator{
			PublicKey:                  pubkeyOf(v.Address),
			WithdrawalCredentials:      credentialsOf(v.Address),
			EffectiveBalance:           phase0.Gwei(eff),
			ActivationEligibilityEpoch: act,
			ActivationEpoch:            act,
			ExitEpoch:                  FarFuture,
			WithdrawableEpoch:          FarFuture,
		}
		balances[i] = phase0.Gwei(bal)
		if signed[v.Address] {
			curPart[i] = 0b111
			prevPart[i] = 0b111
		}
	}

	hist := spec.SlotsPerHistoricalRoot
	blockRoots := make([]phase0.Root, hist)
	stateRoots := make([]phase0.Root, hist)
	for s := meta.Slot; s+hist > meta.Slot && s < meta.Slot+1; s-- {
		if m, err := b.Chain.BlockAtOrBeforeSlot(ctx, s); err == nil && m != nil {
			blockRoots[s%hist] = phase0.Root(m.Hash)
			stateRoots[s%hist] = StateRootFor(m)
		}
		if s == 0 {
			break
		}
	}

	lookahead := make([]phase0.ValidatorIndex, (spec.MinSeedLookahead+1)*S)
	for i := range lookahead {
		slot := uint64(epoch)*S + uint64(i)
		if leader, err := b.Chain.LeaderOfSlot(ctx, slot); err == nil && leader != (common.Address{}) {
			lookahead[i] = phase0.ValidatorIndex(b.Chain.Registry.Index(leader, number, slot))
		}
	}

	sc := b.syncCommittee()
	syncPub := make([]phase0.BLSPubKey, len(sc))
	parsed := make([]*blsu.Pubkey, len(sc))
	for i, a := range sc {
		syncPub[i] = pubkeyOf(a)
		parsed[i] = blsPubkeyOf(a)
	}
	syncCommittee := &altair.SyncCommittee{Pubkeys: syncPub}
	if agg, err := blsu.AggregatePubkeys(parsed); err == nil {
		syncCommittee.AggregatePubkey = phase0.BLSPubKey(agg.Serialize())
	}

	payloadHeader, err := b.payloadHeader(bb.Block.Message.Body.ExecutionPayload)
	if err != nil {
		return nil, err
	}
	prevJust, curJust, fin := b.Finality(ctx, meta)

	genesisValidatorsRoot := phase0.Root(b.Chain.Genesis.Hash)
	fork := ForkVersion(6, b.Chain.Cfg.ChainID)
	return &fulu.BeaconState{
		GenesisTime:                  b.Chain.BeaconGenesisTime,
		GenesisValidatorsRoot:        genesisValidatorsRoot,
		Slot:                         phase0.Slot(meta.Slot),
		Fork:                         &phase0.Fork{PreviousVersion: fork, CurrentVersion: fork, Epoch: 0},
		LatestBlockHeader:            &latest,
		BlockRoots:                   blockRoots,
		StateRoots:                   stateRoots,
		HistoricalRoots:              []phase0.Root{},
		ETH1Data:                     bb.Block.Message.Body.ETH1Data,
		ETH1DataVotes:                []*phase0.ETH1Data{},
		ETH1DepositIndex:             uint64(len(all)),
		Validators:                   validators,
		Balances:                     balances,
		RANDAOMixes:                  make([]phase0.Root, spec.EpochsPerHistoricalVector),
		Slashings:                    make([]phase0.Gwei, spec.EpochsPerSlashingVector),
		PreviousEpochParticipation:   prevPart,
		CurrentEpochParticipation:    curPart,
		JustificationBits:            bitfield.Bitvector4{0x07},
		PreviousJustifiedCheckpoint:  prevJust,
		CurrentJustifiedCheckpoint:   curJust,
		FinalizedCheckpoint:          fin,
		InactivityScores:             inactivity,
		CurrentSyncCommittee:         syncCommittee,
		NextSyncCommittee:            syncCommittee,
		LatestExecutionPayloadHeader: payloadHeader,
		HistoricalSummaries:          []*capella.HistoricalSummary{},
		DepositRequestsStartIndex:    ^uint64(0),
		PendingDeposits:              []*electra.PendingDeposit{},
		PendingPartialWithdrawals:    []*electra.PendingPartialWithdrawal{},
		PendingConsolidations:        []*electra.PendingConsolidation{},
		ProposerLookahead:            lookahead,
	}, nil
}
