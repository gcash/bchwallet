package chain

import (
	"errors"
	"testing"
	"time"

	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchwallet/waddrmgr"
)

// tickChain is a chain of headers.
type tickChain struct {
	hashes  []chainhash.Hash
	headers map[chainhash.Hash]*wire.BlockHeader
	reads   int
	err     error
}

// newTickChain returns a chain with a block at each of the times.
func newTickChain(times ...int64) *tickChain {
	c := &tickChain{headers: make(map[chainhash.Hash]*wire.BlockHeader)}
	c.add(times...)
	return c
}

func (c *tickChain) add(times ...int64) {
	for _, t := range times {
		header := &wire.BlockHeader{Timestamp: time.Unix(t, 0)}
		if len(c.hashes) > 0 {
			header.PrevBlock = c.hashes[len(c.hashes)-1]
		}
		hash := header.BlockHash()
		c.hashes = append(c.hashes, hash)
		c.headers[hash] = header
	}
}

func (c *tickChain) GetBlockHash(height int64) (*chainhash.Hash, error) {
	c.reads++
	if c.err != nil {
		return nil, c.err
	}
	if height < 0 || height >= int64(len(c.hashes)) {
		return nil, errors.New("no such block")
	}
	return &c.hashes[height], nil
}

func (c *tickChain) GetBlockHeader(hash *chainhash.Hash) (*wire.BlockHeader, error) {
	c.reads++
	return c.headers[*hash], c.err
}

func (c *tickChain) block(height int32) *waddrmgr.BlockStamp {
	hash := c.hashes[height]
	return &waddrmgr.BlockStamp{Height: height, Hash: hash,
		Timestamp: c.headers[hash].Timestamp}
}

// blockTimes returns n times, step apart, from start.
func blockTimes(n int, start, step int64) []int64 {
	times := make([]int64, n)
	for i := range times {
		times[i] = start + int64(i)*step
	}
	return times
}

// TestTickSchedules checks that the activation block is the first whose median time
// past reached the activation time, wherever the tip is, that it's kept once found,
// and that it's looked for again when a reorg replaced it.
func TestTickSchedules(t *testing.T) {
	// The block at height 100 is the first at the activation time, and the
	// sixth from there on, at 105, the first with it as its median.
	c := newTickChain(blockTimes(300, 0, 600)...)
	const activation, activationTime = 105, 100 * 600

	var schedules TickSchedules
	check := func(tip, wantHeight int32, wantActive bool) {
		t.Helper()
		for name, s := range map[string]*TickSchedules{"kept": &schedules, "new": {}} {
			ticks, err := s.After(c, c.block(tip), activationTime)
			if err != nil {
				t.Fatal(err)
			}
			height, active := ticks.Active()
			if active != wantActive || height != wantHeight || ticks.NextHeight() != tip+1 {
				t.Errorf("%s, tip %d: activation %d, %v, next %d, want %d, %v",
					name, tip, height, active, ticks.NextHeight(),
					wantHeight, wantActive)
			}
		}
	}
	check(99, 0, false)
	if c.reads != 0 {
		t.Errorf("%d reads before the upgrade can be active", c.reads)
	}
	check(activation-1, 0, false)
	check(activation, activation, true)
	check(299, activation, true)

	c.reads = 0
	if _, err := schedules.After(c, c.block(299), activationTime); err != nil {
		t.Fatal(err)
	}
	if c.reads != 1 {
		t.Errorf("%d reads once the activation block is known, want 1", c.reads)
	}

	// A branch from height 90 whose blocks come twice as fast reaches the
	// activation time at height 110, and has it as its median at 115.
	c.hashes = c.hashes[:91]
	c.add(blockTimes(200, 90*600+300, 300)...)
	check(100, 0, false)
	check(290, 115, true)

	c.err = errors.New("no connection")
	if _, err := schedules.After(c, c.block(290), activationTime); err == nil {
		t.Error("no error from a source that has none")
	}
}

// TestTickSchedulesShortChain checks chains that have the upgrade from their first
// blocks, whose medians are of fewer than 11.
func TestTickSchedulesShortChain(t *testing.T) {
	c := newTickChain(0, 1000, 1001, 1002)
	var schedules TickSchedules
	ticks, err := schedules.After(c, c.block(3), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if height, active := ticks.Active(); !active || height != 1 {
		t.Errorf("activation %d, %v, want 1", height, active)
	}
}
