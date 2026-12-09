package xdpos

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ethereum/go-ethereum/common"
)

// ValidatorEntry is one synthetic beacon validator: an XDPoS candidate.
// Indices are assigned in order of first appearance and persisted, so they stay
// stable across adapter restarts.
type ValidatorEntry struct {
	Address    common.Address `json:"address"`
	FirstBlock uint64         `json:"firstBlock"`
	FirstSlot  uint64         `json:"firstSlot"`
}

type registryFile struct {
	ChainID     uint64           `json:"chainId"`
	GenesisHash common.Hash      `json:"genesisHash"`
	ScannedTo   uint64           `json:"scannedTo"`
	Validators  []ValidatorEntry `json:"validators"`
}

// Registry maps XDPoS addresses to beacon validator indices.
type Registry struct {
	mu    sync.RWMutex
	path  string
	data  registryFile
	index map[common.Address]uint64
	dirty bool
}

func LoadRegistry(dir string, chainID uint64, genesis common.Hash) (*Registry, error) {
	r := &Registry{index: map[common.Address]uint64{}}
	r.data.ChainID = chainID
	r.data.GenesisHash = genesis
	if dir == "" {
		return r, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	r.path = filepath.Join(dir, fmt.Sprintf("registry-%d.json", chainID))
	raw, err := os.ReadFile(r.path)
	if err == nil {
		var f registryFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("%s: %w", r.path, err)
		}
		if f.GenesisHash != genesis {
			// a re-genesis of the same chain id: start over, keep the old file
			_ = os.Rename(r.path, r.path+".old-"+f.GenesisHash.Hex()[:10])
		} else {
			r.data = f
			for i, v := range f.Validators {
				r.index[v.Address] = uint64(i)
			}
		}
	}
	return r, nil
}

// Index returns the validator index of addr, registering it if unknown.
func (r *Registry) Index(addr common.Address, block, slot uint64) uint64 {
	r.mu.RLock()
	i, ok := r.index[addr]
	r.mu.RUnlock()
	if ok {
		r.mu.Lock()
		v := &r.data.Validators[i]
		if block < v.FirstBlock { // found an earlier appearance
			v.FirstBlock, v.FirstSlot = block, slot
			r.dirty = true
		}
		r.mu.Unlock()
		return i
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if i, ok := r.index[addr]; ok {
		return i
	}
	i = uint64(len(r.data.Validators))
	r.data.Validators = append(r.data.Validators, ValidatorEntry{Address: addr, FirstBlock: block, FirstSlot: slot})
	r.index[addr] = i
	r.dirty = true
	return i
}

// Lookup returns the index of addr without registering it.
func (r *Registry) Lookup(addr common.Address) (uint64, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	i, ok := r.index[addr]
	return i, ok
}

// All returns every registered validator. Every state lists all of them, with
// activation_epoch = epoch of first appearance, so a validator record is the
// same in every state (earlier states simply show it as pending).
func (r *Registry) All() []ValidatorEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ValidatorEntry(nil), r.data.Validators...)
}

func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.data.Validators)
}

func (r *Registry) ScannedTo() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.data.ScannedTo
}

func (r *Registry) SetScannedTo(n uint64) {
	r.mu.Lock()
	r.data.ScannedTo = n
	r.dirty = true
	r.mu.Unlock()
	r.Save()
}

// Save writes the registry if it changed.
func (r *Registry) Save() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.dirty || r.path == "" {
		return
	}
	raw, err := json.MarshalIndent(&r.data, "", "  ")
	if err != nil {
		return
	}
	tmp := r.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil && os.Rename(tmp, r.path) == nil {
		r.dirty = false
	}
}
