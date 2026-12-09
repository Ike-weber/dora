package xdpos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/sirupsen/logrus"
)

// ChainConfig holds the XDPoS parameters the adapter needs.
type ChainConfig struct {
	ChainID       uint64
	Epoch         uint64 // XDPoS epoch length in rounds/blocks (900)
	Gap           uint64
	SwitchBlock   uint64 // last V1 block; V2 starts at SwitchBlock+1
	PQBlock       uint64 // pqConsensusBlock (0 = unknown / not PQ)
	CertThreshold float64
}

// LoadGenesisConfig reads the XDPoS parameters from a genesis.json.
func LoadGenesisConfig(path string) (*ChainConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var g struct {
		Config struct {
			ChainID uint64 `json:"chainId"`
			XDPoS   struct {
				Epoch            uint64 `json:"epoch"`
				Gap              uint64 `json:"gap"`
				PQConsensusBlock uint64 `json:"pqConsensusBlock"`
				V2               struct {
					SwitchBlock uint64 `json:"switchBlock"`
					Config      struct {
						CertificateThreshold float64 `json:"certificateThreshold"`
					} `json:"config"`
				} `json:"v2"`
			} `json:"XDPoS"`
		} `json:"config"`
	}
	if err := json.Unmarshal(data, &g); err != nil {
		return nil, err
	}
	c := g.Config
	return &ChainConfig{
		ChainID:       c.ChainID,
		Epoch:         c.XDPoS.Epoch,
		Gap:           c.XDPoS.Gap,
		SwitchBlock:   c.XDPoS.V2.SwitchBlock,
		PQBlock:       c.XDPoS.PQConsensusBlock,
		CertThreshold: c.XDPoS.V2.Config.CertificateThreshold,
	}, nil
}

// BlockMeta is the light per-block data used for slot mapping and duties.
type BlockMeta struct {
	Number     uint64
	Hash       common.Hash
	ParentHash common.Hash
	Round      uint64 // 0 for V1 blocks
	Slot       uint64
	Proposer   common.Address
	Timestamp  uint64
	Committed  bool
	fetched    time.Time
}

// Masternodes is the XDPoS validator set for one epoch.
type Masternodes struct {
	Epoch       uint64
	Masternodes []common.Address
	Penalty     []common.Address
	Standby     []common.Address
}

// Chain is the adapter's view of the XDPoS chain.
type Chain struct {
	rpc *RPC
	log logrus.FieldLogger
	Cfg ChainConfig

	Genesis     *BlockMeta
	GenesisTime uint64 // the chain's real genesis timestamp
	// BeaconGenesisTime is the genesis time reported to dora. XDPoS rounds are
	// not wall-clock slots (timeouts take 10 s, devnets pause), so by default it
	// is aligned at startup so that the head's slot is "now".
	BeaconGenesisTime uint64
	V1Signers         []common.Address
	SlotSeconds       uint64

	Registry *Registry

	metas    *lru.Cache[uint64, *BlockMeta]
	byHash   *lru.Cache[common.Hash, uint64]
	bySlot   *lru.Cache[uint64, uint64] // slot -> number (only slots that have a block)
	mnCache  *lru.Cache[uint64, *Masternodes]
	v1Sets   *lru.Cache[uint64, []common.Address]
	capCache *lru.Cache[string, uint64]

	headMu    sync.RWMutex
	head      *BlockMeta
	committed *BlockMeta

	// replayHead, when > 0, caps the visible head (replay mode: present a
	// stopped or historical chain as if it were advancing).
	replayHead uint64
}

// SetReplay enables replay mode starting at block number from.
func (c *Chain) SetReplay(from uint64) {
	c.headMu.Lock()
	c.replayHead = from
	c.headMu.Unlock()
}

// AdvanceReplay moves the replay head to the newest block whose slot has
// started on the (aligned) wall clock. No-op when replay is off.
func (c *Chain) AdvanceReplay(ctx context.Context) {
	c.headMu.RLock()
	cur := c.replayHead
	c.headMu.RUnlock()
	if cur == 0 || c.SlotSeconds == 0 {
		return
	}
	now := uint64(time.Now().Unix())
	if now < c.BeaconGenesisTime {
		return
	}
	wallSlot := (now - c.BeaconGenesisTime) / c.SlotSeconds
	// walk forward from the current replay head while the next block's slot has started
	next := cur
	for i := 0; i < 64; i++ {
		m, err := c.Meta(ctx, next+1)
		if err != nil || m.Slot > wallSlot {
			break
		}
		next++
	}
	if next > cur {
		c.headMu.Lock()
		c.replayHead = next
		c.headMu.Unlock()
	}
}

func NewChain(ctx context.Context, rpc *RPC, cfg *ChainConfig, dataDir string, log logrus.FieldLogger) (*Chain, error) {
	c := &Chain{rpc: rpc, log: log}
	c.metas, _ = lru.New[uint64, *BlockMeta](200000)
	c.byHash, _ = lru.New[common.Hash, uint64](200000)
	c.bySlot, _ = lru.New[uint64, uint64](200000)
	c.mnCache, _ = lru.New[uint64, *Masternodes](4096)
	c.v1Sets, _ = lru.New[uint64, []common.Address](1024)
	c.capCache, _ = lru.New[string, uint64](8192)

	var chainID hexutil.Uint64
	if err := rpc.Call(ctx, &chainID, "eth_chainId"); err != nil {
		return nil, fmt.Errorf("eth_chainId: %w", err)
	}
	if cfg == nil {
		cfg = &ChainConfig{}
	}
	c.Cfg = *cfg
	if c.Cfg.ChainID == 0 {
		c.Cfg.ChainID = uint64(chainID)
	} else if c.Cfg.ChainID != uint64(chainID) {
		return nil, fmt.Errorf("genesis chainId %d != node chainId %d", c.Cfg.ChainID, uint64(chainID))
	}
	if c.Cfg.Epoch == 0 {
		c.Cfg.Epoch = 900
	}
	if c.Cfg.CertThreshold == 0 {
		c.Cfg.CertThreshold = 0.667
	}

	gh, err := c.fetchHeader(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("genesis header: %w", err)
	}
	c.GenesisTime = uint64(gh.Time)
	c.BeaconGenesisTime = c.GenesisTime
	c.V1Signers = v1CheckpointSigners(gh.Extra)
	c.Genesis = &BlockMeta{Number: 0, Hash: gh.Hash, Timestamp: uint64(gh.Time), Committed: true, fetched: time.Now()}
	c.addMeta(c.Genesis)

	if c.Cfg.SwitchBlock == 0 {
		sb, err := c.detectSwitchBlock(ctx)
		if err != nil {
			return nil, fmt.Errorf("detect v2 switch block: %w", err)
		}
		c.Cfg.SwitchBlock = sb
	}
	log.Infof("xdpos chain %d: genesis %s, %d genesis signers, v2 from block %d, epoch %d",
		c.Cfg.ChainID, gh.Hash.Hex(), len(c.V1Signers), c.Cfg.SwitchBlock+1, c.Cfg.Epoch)

	c.Registry, err = LoadRegistry(dataDir, c.Cfg.ChainID, gh.Hash)
	if err != nil {
		return nil, err
	}
	for _, s := range c.V1Signers {
		c.Registry.Index(s, 0, 0)
	}

	if _, err := c.RefreshHead(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Chain) addMeta(m *BlockMeta) {
	c.metas.Add(m.Number, m)
	c.byHash.Add(m.Hash, m.Number)
	c.bySlot.Add(m.Slot, m.Number)
}

// AlignClock sets the reported genesis time so that the current head's slot
// starts now (slotSeconds per slot).
func (c *Chain) AlignClock(slotSeconds uint64) {
	c.SlotSeconds = slotSeconds
	head := c.Head()
	now := uint64(time.Now().Unix())
	if d := head.Slot * slotSeconds; now > d {
		c.BeaconGenesisTime = now - d
	}
}

// SlotOfRound maps a V2 round to its slot.
func (c *Chain) SlotOfRound(round uint64) uint64 { return c.Cfg.SwitchBlock + round }

// IsV2Slot reports whether the slot belongs to the V2 (round-based) range.
func (c *Chain) IsV2Slot(slot uint64) bool { return slot > c.Cfg.SwitchBlock }

func (c *Chain) fetchHeader(ctx context.Context, number uint64) (*rawHeader, error) {
	var h rawHeader
	if err := c.rpc.Call(ctx, &h, "eth_getBlockByNumber", hexutil.EncodeUint64(number), false); err != nil {
		return nil, err
	}
	return &h, nil
}

// FetchBlock returns the full block (with transaction objects).
func (c *Chain) FetchBlock(ctx context.Context, number uint64) (*rawHeader, error) {
	var h rawHeader
	if err := c.rpc.Call(ctx, &h, "eth_getBlockByNumber", hexutil.EncodeUint64(number), true); err != nil {
		return nil, err
	}
	return &h, nil
}

type v2BlockResp struct {
	Hash       common.Hash `json:"Hash"`
	Round      uint64      `json:"Round"`
	Number     uint64      `json:"Number"`
	ParentHash common.Hash `json:"ParentHash"`
	Committed  bool        `json:"Committed"`
	Miner      common.Hash `json:"Miner"`
	Timestamp  uint64      `json:"Timestamp"`
}

// detectSwitchBlock finds the last V1 block by binary search on the round.
func (c *Chain) detectSwitchBlock(ctx context.Context) (uint64, error) {
	var head hexutil.Uint64
	if err := c.rpc.Call(ctx, &head, "eth_blockNumber"); err != nil {
		return 0, err
	}
	lo, hi := uint64(0), uint64(head) // round(lo)==0 invariant; find first round>0
	var r v2BlockResp
	if err := c.rpc.Call(ctx, &r, "XDPoS_getV2BlockByNumber", hexutil.EncodeUint64(hi)); err != nil {
		return 0, err
	}
	if r.Round == 0 {
		return uint64(head) + 1<<40, nil // still V1 everywhere
	}
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if err := c.rpc.Call(ctx, &r, "XDPoS_getV2BlockByNumber", hexutil.EncodeUint64(mid)); err != nil {
			return 0, err
		}
		if r.Round == 0 {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo, nil
}

// Meta returns the block meta for a number (nil if beyond head).
func (c *Chain) Meta(ctx context.Context, number uint64) (*BlockMeta, error) {
	if m, ok := c.metas.Get(number); ok {
		if m.Committed || time.Since(m.fetched) < 2*time.Second {
			return m, nil
		}
	}
	var r v2BlockResp
	if err := c.rpc.Call(ctx, &r, "XDPoS_getV2BlockByNumber", hexutil.EncodeUint64(number)); err != nil {
		return nil, err
	}
	if r.Hash == (common.Hash{}) {
		return nil, ErrNotFound
	}
	m := &BlockMeta{
		Number: number, Hash: r.Hash, ParentHash: r.ParentHash, Round: r.Round,
		Timestamp: r.Timestamp, Committed: r.Committed, fetched: time.Now(),
	}
	if number > c.Cfg.SwitchBlock {
		m.Slot = c.SlotOfRound(r.Round)
		m.Proposer = common.BytesToAddress(r.Miner[:])
	} else {
		m.Slot = number
		if number > 0 {
			h, err := c.fetchHeader(ctx, number)
			if err != nil {
				return nil, err
			}
			if s, err := v1Signer(h); err == nil {
				m.Proposer = s
			}
			// XDPoS_getV2BlockByNumber leaves ParentHash empty for V1 blocks;
			// a zero parent root makes dora's backfill fail on young chains.
			if m.ParentHash == (common.Hash{}) {
				m.ParentHash = h.ParentHash
			}
		}
		// V1 blocks are final once V2 runs, or a full epoch deep.
		m.Committed = true
	}
	if old, ok := c.metas.Get(number); ok && old.Hash != m.Hash {
		c.bySlot.Remove(old.Slot)
		c.byHash.Remove(old.Hash)
	}
	c.addMeta(m)
	return m, nil
}

// MetaByHash resolves a block hash.
func (c *Chain) MetaByHash(ctx context.Context, hash common.Hash) (*BlockMeta, error) {
	if n, ok := c.byHash.Get(hash); ok {
		m, err := c.Meta(ctx, n)
		if err == nil && m.Hash == hash {
			return m, nil
		}
	}
	var h struct {
		Number hexutil.Uint64 `json:"number"`
	}
	if err := c.rpc.Call(ctx, &h, "eth_getBlockByHash", hash, false); err != nil {
		return nil, err
	}
	m, err := c.Meta(ctx, uint64(h.Number))
	if err != nil {
		return nil, err
	}
	if m.Hash != hash {
		return nil, ErrNotFound // non-canonical
	}
	return m, nil
}

// RefreshHead reloads the chain head.
func (c *Chain) RefreshHead(ctx context.Context) (*BlockMeta, error) {
	var n hexutil.Uint64
	if err := c.rpc.Call(ctx, &n, "eth_blockNumber"); err != nil {
		return nil, err
	}
	c.headMu.RLock()
	if c.replayHead > 0 && c.replayHead < uint64(n) {
		n = hexutil.Uint64(c.replayHead)
	}
	c.headMu.RUnlock()
	c.metas.Remove(uint64(n)) // force refresh of the tip
	m, err := c.Meta(ctx, uint64(n))
	if err != nil {
		return nil, err
	}
	c.headMu.Lock()
	c.head = m
	c.headMu.Unlock()
	return m, nil
}

// LatestCommitted returns the newest block XDPoS has committed (3-chain rule).
// Committed blocks form a prefix of the chain, so a binary search finds it
// even when the tip has been uncommitted for long (stall / livelock).
func (c *Chain) LatestCommitted(ctx context.Context) *BlockMeta {
	head := c.Head()
	for n := head.Number; n > 0 && head.Number-n < 8; n-- {
		if m, err := c.Meta(ctx, n); err == nil && m.Committed {
			c.setCommitted(m)
			return m
		}
	}
	c.headMu.RLock()
	lo := c.committed
	c.headMu.RUnlock()
	if lo == nil || lo.Number > head.Number {
		lo = c.Genesis
	}
	hi := head.Number // known uncommitted
	for hi-lo.Number > 1 {
		mid := (lo.Number + hi) / 2
		m, err := c.Meta(ctx, mid)
		if err != nil {
			break
		}
		if m.Committed {
			lo = m
		} else {
			hi = mid
		}
	}
	c.setCommitted(lo)
	return lo
}

func (c *Chain) setCommitted(m *BlockMeta) {
	c.headMu.Lock()
	if c.committed == nil || m.Number > c.committed.Number || m.Number < c.committed.Number-1000 {
		c.committed = m
	}
	c.headMu.Unlock()
}

func (c *Chain) Head() *BlockMeta {
	c.headMu.RLock()
	defer c.headMu.RUnlock()
	return c.head
}

// BlockAtSlot returns the canonical block exactly at slot, or nil if the slot
// was missed (a timed-out round).
func (c *Chain) BlockAtSlot(ctx context.Context, slot uint64) (*BlockMeta, error) {
	m, err := c.blockAtOrBeforeSlot(ctx, slot)
	if err != nil || m == nil || m.Slot != slot {
		return nil, err
	}
	return m, nil
}

// BlockAtOrBeforeSlot returns the latest canonical block with Slot <= slot.
func (c *Chain) BlockAtOrBeforeSlot(ctx context.Context, slot uint64) (*BlockMeta, error) {
	return c.blockAtOrBeforeSlot(ctx, slot)
}

func (c *Chain) blockAtOrBeforeSlot(ctx context.Context, slot uint64) (*BlockMeta, error) {
	head := c.Head()
	if slot >= head.Slot {
		return head, nil
	}
	if n, ok := c.bySlot.Get(slot); ok {
		if m, err := c.Meta(ctx, n); err == nil && m.Slot == slot {
			return m, nil
		}
	}
	if slot <= c.Cfg.SwitchBlock {
		return c.Meta(ctx, slot)
	}
	// V2: find the largest number with Slot <= slot. Each block advances the
	// round by >= 1, so number <= SwitchBlock + round and the gap between them
	// only grows; search between the switch block and the head.
	lo, err := c.Meta(ctx, c.Cfg.SwitchBlock) // Slot = SwitchBlock < slot
	if err != nil {
		return nil, err
	}
	hi := head // hi.Slot > slot
	for iter := 0; hi.Number-lo.Number > 1; iter++ {
		// Every block advances the slot by >= 1, so the answer n satisfies
		//   n <= lo.Number + (slot - lo.Slot)   and   n >= hi.Number - (hi.Slot - slot).
		upper := lo.Number + (slot - lo.Slot)
		if upper > hi.Number-1 {
			upper = hi.Number - 1
		}
		lower := lo.Number + 1
		if d := hi.Slot - slot; hi.Number > d && hi.Number-d > lower {
			lower = hi.Number - d
		}
		if lower > upper {
			return lo, nil
		}
		var guess uint64
		switch {
		case iter == 0:
			guess = upper // exact when no round was missed since lo
		case iter == 1:
			guess = lower // exact when no round was missed before hi
		default:
			guess = (lower + upper + 1) / 2
		}
		m, err := c.Meta(ctx, guess)
		if err != nil {
			return nil, err
		}
		switch {
		case m.Slot == slot:
			return m, nil
		case m.Slot < slot:
			lo = m
		default:
			hi = m
		}
	}
	return lo, nil
}

// MasternodesForSlot returns the XDPoS set governing a slot.
func (c *Chain) MasternodesForSlot(ctx context.Context, slot uint64) (*Masternodes, error) {
	if !c.IsV2Slot(slot) {
		return c.v1SetFor(ctx, slot)
	}
	round := slot - c.Cfg.SwitchBlock
	ep := round / c.Cfg.Epoch
	if mn, ok := c.mnCache.Get(ep); ok {
		return mn, nil
	}
	// find a block inside this epoch
	m, err := c.BlockAtOrBeforeSlot(ctx, slot)
	if err != nil {
		return nil, err
	}
	if m.Number <= c.Cfg.SwitchBlock || m.Round/c.Cfg.Epoch != ep {
		// look forward to the first block of the epoch
		head := c.Head()
		next, err := c.BlockAtOrBeforeSlot(ctx, c.SlotOfRound((ep+1)*c.Cfg.Epoch)-1)
		if err == nil && next.Round/c.Cfg.Epoch == ep && next.Number > c.Cfg.SwitchBlock {
			m = next
		} else {
			m = head // epoch not produced yet: best effort
		}
	}
	mn, err := c.masternodesAt(ctx, m.Number)
	if err != nil {
		return nil, err
	}
	if m.Round/c.Cfg.Epoch == ep {
		c.mnCache.Add(ep, mn)
	}
	return mn, nil
}

func (c *Chain) masternodesAt(ctx context.Context, number uint64) (*Masternodes, error) {
	var r struct {
		Epoch        uint64           `json:"Epoch"`
		Number       uint64           `json:"Number"`
		Round        uint64           `json:"Round"`
		Masternodes  []common.Address `json:"Masternodes"`
		Penalty      []common.Address `json:"Penalty"`
		Standbynodes []common.Address `json:"Standbynodes"`
		Error        *string          `json:"Error"`
	}
	if err := c.rpc.Call(ctx, &r, "XDPoS_getMasternodesByNumber", hexutil.EncodeUint64(number)); err != nil {
		return nil, err
	}
	if r.Error != nil && *r.Error != "" {
		return nil, errors.New(*r.Error)
	}
	mn := &Masternodes{Epoch: r.Epoch, Masternodes: r.Masternodes, Penalty: r.Penalty, Standby: r.Standbynodes}
	slot := c.SlotOfRound(r.Round)
	for _, set := range [][]common.Address{mn.Masternodes, mn.Penalty, mn.Standby} {
		for _, a := range set {
			c.Registry.Index(a, number, slot)
		}
	}
	return mn, nil
}

// v1SetFor returns the V1 signer set from the governing checkpoint.
func (c *Chain) v1SetFor(ctx context.Context, slot uint64) (*Masternodes, error) {
	cp := slot - slot%c.Cfg.Epoch
	if s, ok := c.v1Sets.Get(cp); ok {
		return &Masternodes{Epoch: cp / c.Cfg.Epoch, Masternodes: s}, nil
	}
	h, err := c.fetchHeader(ctx, cp)
	if err != nil {
		return nil, err
	}
	signers := v1CheckpointSigners(h.Extra)
	if cp == 0 || len(signers) == 0 {
		signers = c.V1Signers
	}
	for _, a := range signers {
		c.Registry.Index(a, cp, cp)
	}
	c.v1Sets.Add(cp, signers)
	return &Masternodes{Epoch: cp / c.Cfg.Epoch, Masternodes: signers}, nil
}

// LeaderOfSlot returns the XDPoS leader for a slot (round-robin in V2; V1
// uses the actual sealer when a block exists).
func (c *Chain) LeaderOfSlot(ctx context.Context, slot uint64) (common.Address, error) {
	if !c.IsV2Slot(slot) {
		if m, err := c.BlockAtSlot(ctx, slot); err == nil && m != nil && m.Proposer != (common.Address{}) {
			return m.Proposer, nil
		}
		set, err := c.v1SetFor(ctx, slot)
		if err != nil || len(set.Masternodes) == 0 {
			return common.Address{}, err
		}
		return set.Masternodes[slot%uint64(len(set.Masternodes))], nil
	}
	mn, err := c.MasternodesForSlot(ctx, slot)
	if err != nil {
		return common.Address{}, err
	}
	if len(mn.Masternodes) == 0 {
		return common.Address{}, errors.New("empty masternode set")
	}
	round := slot - c.Cfg.SwitchBlock
	return mn.Masternodes[round%c.Cfg.Epoch%uint64(len(mn.Masternodes))], nil
}

// CandidateCap returns a candidate's stake (wei) from the 0x88 validator
// contract, cached per XDPoS epoch.
func (c *Chain) CandidateCap(ctx context.Context, addr common.Address, number uint64) *big.Int {
	key := fmt.Sprintf("%x-%d", addr, number/c.Cfg.Epoch)
	if v, ok := c.capCache.Get(key); ok {
		return new(big.Int).Mul(new(big.Int).SetUint64(v), big.NewInt(1e9))
	}
	// getCandidateCap(address) = 0x58e7525f
	data := "0x58e7525f000000000000000000000000" + common.Bytes2Hex(addr[:])
	var out hexutil.Bytes
	err := c.rpc.Call(ctx, &out, "eth_call", map[string]any{
		"to": "0x0000000000000000000000000000000000000088", "data": data,
	}, hexutil.EncodeUint64(number))
	gwei := uint64(0)
	if err == nil && len(out) == 32 {
		gwei = new(big.Int).Div(new(big.Int).SetBytes(out), big.NewInt(1e9)).Uint64()
	}
	c.capCache.Add(key, gwei)
	return new(big.Int).Mul(new(big.Int).SetUint64(gwei), big.NewInt(1e9))
}

// ScanRegistry walks the chain once at startup so that validator indices are
// assigned in order of first appearance.
func (c *Chain) ScanRegistry(ctx context.Context) {
	head := c.Head()
	step := c.Cfg.Epoch / 3
	if step == 0 {
		step = 300
	}
	start := c.Registry.ScannedTo()
	if start <= c.Cfg.SwitchBlock {
		start = c.Cfg.SwitchBlock + 1
	}
	nums := []uint64{}
	for n := start; n <= head.Number; n += step {
		nums = append(nums, n)
	}
	nums = append(nums, head.Number)
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	for i := 0; i < len(nums); i += 100 {
		end := i + 100
		if end > len(nums) {
			end = len(nums)
		}
		type mnResp struct {
			Round        uint64           `json:"Round"`
			Masternodes  []common.Address `json:"Masternodes"`
			Penalty      []common.Address `json:"Penalty"`
			Standbynodes []common.Address `json:"Standbynodes"`
		}
		batch := make([]BatchElem, 0, end-i)
		res := make([]mnResp, end-i)
		for j := i; j < end; j++ {
			batch = append(batch, BatchElem{Method: "XDPoS_getMasternodesByNumber", Params: []any{hexutil.EncodeUint64(nums[j])}, Result: &res[j-i]})
		}
		if err := c.rpc.Batch(ctx, batch); err != nil {
			c.log.Warnf("registry scan: %v", err)
			return
		}
		for j := range batch {
			if batch[j].Err != nil {
				continue
			}
			slot := c.SlotOfRound(res[j].Round)
			for _, set := range [][]common.Address{res[j].Masternodes, res[j].Penalty, res[j].Standbynodes} {
				for _, a := range set {
					c.Registry.Index(a, nums[i+j], slot)
				}
			}
		}
	}
	c.Registry.SetScannedTo(head.Number)
	c.log.Infof("registry scan done: %d validators", c.Registry.Len())
}
