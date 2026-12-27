package chain

import (
	"slices"
	"sort"
	"sync"

	"github.com/gcash/bchd/blockchain"
	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchwallet/waddrmgr"
)

// medianTimeBlocks is how many blocks the median time past is the median of.
const medianTimeBlocks = 11

// HeaderSource gives the headers of the best chain, as every chain backend does.
type HeaderSource interface {
	GetBlockHash(height int64) (*chainhash.Hash, error)
	GetBlockHeader(hash *chainhash.Hash) (*wire.BlockHeader, error)
}

// TickSchedules gives the target intervals of a chain's blocks, in ticks: 600 up to
// the activation block of the 2027 upgrade, CHIP-2025-03, and 60 after it.  It keeps
// the activation block once found.  The zero value is ready to use.
type TickSchedules struct {
	mtx              sync.Mutex
	activationHash   chainhash.Hash // Zero until it's found.
	activationHeight int32
}

// After returns the schedule for the block after tip, on a network where the upgrade
// activates at activationTime.  It only asks the source for headers once the upgrade
// can be active.
func (t *TickSchedules) After(source HeaderSource, tip *waddrmgr.BlockStamp,
	activationTime uint64) (blockchain.TickSchedule, error) {

	next := tip.Height + 1
	inactive := blockchain.NewTickSchedule(next, 0, false)

	// The median time past of a block is never after the block's own time.
	if !blockchain.Upgrade2027Active(tip.Timestamp.Unix(), activationTime) {
		return inactive, nil
	}

	t.mtx.Lock()
	defer t.mtx.Unlock()

	// Whether a block is the activation block depends only on the blocks before
	// it, so the one found stays right for as long as it's in the chain.
	if t.activationHash != (chainhash.Hash{}) && t.activationHeight <= tip.Height {
		hash, err := source.GetBlockHash(int64(t.activationHeight))
		if err != nil {
			return inactive, err
		}
		if *hash == t.activationHash {
			return blockchain.NewTickSchedule(next, t.activationHeight, true), nil
		}
	}

	var searchErr error
	active := func(height int) bool {
		if searchErr != nil {
			return true
		}
		medianTime, err := medianTimePast(source, int64(height))
		if err != nil {
			searchErr = err
			return true
		}
		return blockchain.Upgrade2027Active(medianTime, activationTime)
	}
	// The median time past never goes back along a chain, so the first block
	// that has it at the activation time is found by halves.
	height := sort.Search(int(tip.Height)+1, active)
	if searchErr != nil {
		return inactive, searchErr
	}
	if height > int(tip.Height) {
		return inactive, nil
	}
	hash, err := source.GetBlockHash(int64(height))
	if err != nil {
		return inactive, err
	}
	t.activationHash, t.activationHeight = *hash, int32(height)
	return blockchain.NewTickSchedule(next, t.activationHeight, true), nil
}

// medianTimePast returns the median time of the block at height and the 10 before it.
// As in the consensus rules, it's the later of the middle two for an even number.
func medianTimePast(source HeaderSource, height int64) (int64, error) {
	hash, err := source.GetBlockHash(height)
	if err != nil {
		return 0, err
	}
	times := make([]int64, 0, medianTimeBlocks)
	for len(times) < medianTimeBlocks && *hash != (chainhash.Hash{}) {
		header, err := source.GetBlockHeader(hash)
		if err != nil {
			return 0, err
		}
		times = append(times, header.Timestamp.Unix())
		hash = &header.PrevBlock
	}
	slices.Sort(times)
	return times[len(times)/2], nil
}
