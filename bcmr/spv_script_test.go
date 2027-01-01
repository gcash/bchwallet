package bcmr

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/txscript"
	"github.com/gcash/bchd/wire"
)

// scriptFilterChains marks the fake chains whose block filters are script filters.
var scriptFilterChains = map[*fakeChain]bool{}

// scriptSpendCalls and categoryOutputCalls count how often a fake chain was
// asked for the script-filter searches, and scriptSpendLooked and categoryLooked
// the heights those searches read, which are only the blocks a script filter
// would match.
var (
	scriptSpendCalls    = map[*fakeChain]int{}
	categoryOutputCalls = map[*fakeChain]int{}
	scriptSpendLooked   = map[*fakeChain][]int32{}
	categoryLooked      = map[*fakeChain][]int32{}
)

func (c *fakeChain) ScriptFilters() bool {
	return scriptFilterChains[c]
}

// SearchScriptSpends walks the chain as SearchSpends does, but reads a block
// only when it creates or spends an output with one of the watched scripts.
func (c *fakeChain) SearchScriptSpends(inputs []ScriptOutPoint, from, to int32,
	found func(SpendFound) []ScriptOutPoint, progress func(height int32),
	_ <-chan struct{}) (int32, error) {

	scriptSpendCalls[c]++
	step := int32(1)
	if from > to {
		step = -1
	}
	watched := make(map[wire.OutPoint]bool, len(inputs))
	scripts := make(map[wire.OutPoint][]byte, len(inputs))
	for _, input := range inputs {
		watched[input.OutPoint] = true
		scripts[input.OutPoint] = input.PkScript
	}
	reached := from - step
	for h := from; h != to+step && len(watched) > 0; h += step {
		if h == c.failAt {
			return reached, errors.New("no peer sent the filter")
		}
		if c.blockTouchesScripts(h, watchedScripts(watched, scripts)) {
			scriptSpendLooked[c] = append(scriptSpendLooked[c], h)
			c.searchBlock(h, watched, func(spend SpendFound) []wire.OutPoint {
				if found == nil {
					return nil
				}
				next := found(spend)
				outpoints := make([]wire.OutPoint, len(next))
				for i, input := range next {
					outpoints[i] = input.OutPoint
					scripts[input.OutPoint] = input.PkScript
				}
				return outpoints
			}, step > 0)
			if c.duringSearch != nil {
				c.duringSearch(h)
			}
		}
		reached = h
		if progress != nil {
			progress(h)
		}
	}
	return reached, nil
}

// SearchCategoryOutputs walks the chain from `from` to `to` and reports each
// transaction that creates an output of one of the categories. A block is read
// only when it creates or spends such an output, and a block that only spends
// one reports nothing.
func (c *fakeChain) SearchCategoryOutputs(categories []chainhash.Hash, from, to int32,
	found func(OutputFound) bool, _ <-chan struct{}) (int32, error) {

	categoryOutputCalls[c]++
	if from < 1 || to < 1 {
		return 0, errors.New("no such block")
	}
	step := int32(1)
	if from > to {
		step = -1
	}
	reached := from - step
	for h := from; h != to+step; h += step {
		if h == c.failAt {
			return reached, errors.New("no peer sent the filter")
		}
		if c.blockTouchesCategories(h, categories) {
			categoryLooked[c] = append(categoryLooked[c], h)
			block := c.blocks[h-1]
			stop := false
			for _, tx := range block.Transactions {
				if !createsCategory(tx, categories) {
					continue
				}
				if found != nil && !found(OutputFound{Tx: tx, Height: h, BlockHash: block.BlockHash()}) {
					stop = true
					break
				}
			}
			if stop {
				return h, nil
			}
		}
		reached = h
	}
	return reached, nil
}

// blockTouchesScripts reports whether a block creates or spends an output whose
// locking script is one of scripts, which is when a script filter matches it.
func (c *fakeChain) blockTouchesScripts(h int32, scripts [][]byte) bool {
	block := c.blocks[h-1]
	for _, tx := range block.Transactions {
		for _, out := range tx.TxOut {
			if scriptWatched(out.PkScript, scripts) {
				return true
			}
		}
		for _, in := range tx.TxIn {
			if scriptWatched(c.lockingScript(in.PreviousOutPoint), scripts) {
				return true
			}
		}
	}
	return false
}

// blockTouchesCategories reports whether a block creates or spends an output
// with tokens of one of the categories, which is when a script filter matches it.
func (c *fakeChain) blockTouchesCategories(h int32, categories []chainhash.Hash) bool {
	block := c.blocks[h-1]
	for _, tx := range block.Transactions {
		if createsCategory(tx, categories) {
			return true
		}
		for _, in := range tx.TxIn {
			out := c.txOut(in.PreviousOutPoint)
			if out != nil && carriesWatched(out, categories) {
				return true
			}
		}
	}
	return false
}

// lockingScript is the locking script of an output the chain created, or nil
// when that output isn't in it.
func (c *fakeChain) lockingScript(op wire.OutPoint) []byte {
	if out := c.txOut(op); out != nil {
		return out.PkScript
	}
	return nil
}

func (c *fakeChain) txOut(op wire.OutPoint) *wire.TxOut {
	for _, block := range c.blocks {
		for _, tx := range block.Transactions {
			if tx.TxHash() != op.Hash {
				continue
			}
			if op.Index >= uint32(len(tx.TxOut)) {
				return nil
			}
			return tx.TxOut[op.Index]
		}
	}
	return nil
}

func watchedScripts(watched map[wire.OutPoint]bool, scripts map[wire.OutPoint][]byte) [][]byte {
	var out [][]byte
	seen := make(map[string]struct{})
	for outpoint, on := range watched {
		if !on {
			continue
		}
		script := scripts[outpoint]
		if _, ok := seen[string(script)]; ok {
			continue
		}
		seen[string(script)] = struct{}{}
		out = append(out, script)
	}
	return out
}

func scriptWatched(script []byte, watched [][]byte) bool {
	for _, want := range watched {
		if bytes.Equal(script, want) {
			return true
		}
	}
	return false
}

func createsCategory(tx *wire.MsgTx, categories []chainhash.Hash) bool {
	for _, out := range tx.TxOut {
		if carriesWatched(out, categories) {
			return true
		}
	}
	return false
}

func carriesWatched(out *wire.TxOut, categories []chainhash.Hash) bool {
	if out.TokenData.IsEmpty() {
		return false
	}
	return slices.Contains(categories, chainhash.Hash(out.TokenData.CategoryID))
}

func withScriptFilters(c *fakeChain) *fakeChain {
	scriptFilterChains[c] = true
	return c
}

// followedToken puts one token on c: its genesis, two further links in the next
// block, and one link above that. Output 0 of each link pays a script of its
// own, so a script filter matches those blocks and no others.
func followedToken(t *testing.T, c *fakeChain) (chainhash.Hash, []*wire.MsgTx) {
	t.Helper()
	category := chainhash.Hash{1}
	genesis := withPublication(t, genesisOf(1, category), 7, "genesis.example")
	genesis.TxOut[0].PkScript = []byte{txscript.OP_NOP, 0x11}
	hop := spendOf(2, genesis.TxHash())
	hop.TxOut[0].PkScript = []byte{txscript.OP_NOP, 0x12}
	last := withPublication(t, spendOf(3, hop.TxHash()), 8, "last.example")
	last.TxOut[0].PkScript = []byte{txscript.OP_NOP, 0x13}
	tail := spendOf(4, last.TxHash())
	tail.TxOut[0].PkScript = []byte{txscript.OP_NOP, 0x14}
	c.put(60, genesis)
	c.put(70, hop, last)
	c.put(80, tail)
	return category, []*wire.MsgTx{genesis, hop, last, tail}
}

func resolveToken(t *testing.T, c *fakeChain, category chainhash.Hash) *State {
	t.Helper()
	state := &State{Category: category}
	resolve(t, NewSPVBackend(c, hintsFor(t, 50)), state)
	return state
}

// TestSPVScriptFiltersFollowAuthchain ensures that on script filters a token's
// genesis is found by its category and its authchain is followed to the head,
// and that the state is the one the same chain gives on regular filters.
func TestSPVScriptFiltersFollowAuthchain(t *testing.T) {
	regularChain := newFakeChain(100)
	regularCategory, regularTxs := followedToken(t, regularChain)
	regular := resolveToken(t, regularChain, regularCategory)

	scriptChain := withScriptFilters(newFakeChain(100))
	scriptCategory, scriptTxs := followedToken(t, scriptChain)
	script := resolveToken(t, scriptChain, scriptCategory)

	// Only the script of the head is kept, on script filters alone.
	tail := scriptTxs[len(scriptTxs)-1]
	if script.HeadScriptTx != tail.TxHash() || !bytes.Equal(script.HeadScript, tail.TxOut[0].PkScript) {
		t.Fatalf("script %x of %v kept", script.HeadScript, script.HeadScriptTx)
	}
	same := *script
	same.HeadScript, same.HeadScriptTx = nil, chainhash.Hash{}
	if !reflect.DeepEqual(regular, &same) {
		t.Fatalf("regular %+v\nscript %+v", regular, script)
	}
	if script.Head() == nil || script.Head().Txid != scriptTxs[len(scriptTxs)-1].TxHash() || len(script.Links) != len(scriptTxs) {
		t.Fatalf("head %+v, %d links", script.Head(), len(script.Links))
	}
	if pub := script.CurrentPublication(); pub == nil || pub.URIs[0] != "last.example" {
		t.Fatalf("publication %+v", pub)
	}
	if regularTxs[0].TxHash() != scriptTxs[0].TxHash() {
		t.Fatalf("chains differ at the genesis")
	}
	if scriptSpendCalls[regularChain] != 0 || categoryOutputCalls[regularChain] != 0 {
		t.Fatalf("regular filters used script searches: spends %d, categories %d",
			scriptSpendCalls[regularChain], categoryOutputCalls[regularChain])
	}
	if !slices.Equal(scriptSpendLooked[scriptChain], []int32{60, 70, 80}) {
		t.Fatalf("blocks read for spends %v", scriptSpendLooked[scriptChain])
	}
}

// TestSPVScriptFiltersTwoGenesesInOneBlock ensures two tokens created in the
// same block are both found on script filters.
func TestSPVScriptFiltersTwoGenesesInOneBlock(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	catA, catB := chainhash.Hash{1}, chainhash.Hash{2}
	genA, genB := genesisOf(1, catA), genesisOf(2, catB)
	c.put(80, genA, genB)
	stateA, stateB := &State{Category: catA}, &State{Category: catB}
	resolve(t, NewSPVBackend(c, hintsFor(t, 50)), stateA, stateB)
	if stateA.Head() == nil || stateA.Head().Txid != genA.TxHash() || stateA.Status != StatusVerified {
		t.Fatalf("first %+v", stateA)
	}
	if stateB.Head() == nil || stateB.Head().Txid != genB.TxHash() || stateB.Status != StatusVerified {
		t.Fatalf("second %+v", stateB)
	}
}

// TestSPVScriptFiltersTransferIsNotGenesis ensures a search above a token's
// genesis that sees a transfer of the category doesn't take the transfer for
// the genesis or change the token's state.
func TestSPVScriptFiltersTransferIsNotGenesis(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	category := chainhash.Hash{1}
	genesis := genesisOf(1, category)
	c.put(60, genesis)
	transfer := spendOf(9, chainhash.Hash{0x99})
	var id [32]byte
	copy(id[:], category[:])
	transfer.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}, wire.TokenData{
		CategoryID: id, Amount: 5, BitField: wire.HAS_AMOUNT,
	}))
	c.put(90, transfer)

	b := NewSPVBackend(c, hintsFor(t, 50))
	state := &State{Category: category}
	resolve(t, b, state)
	if state.Head() == nil || state.Head().Txid != genesis.TxHash() || len(state.Links) != 1 {
		t.Fatalf("after the genesis search %+v", state)
	}
	before := append([]Link(nil), state.Links...)
	reported := false
	if _, err := b.searchGenesisSpends(context.Background(), []wire.OutPoint{{Hash: category}}, 70, 100,
		func(SpendFound) []wire.OutPoint {
			reported = true
			return nil
		}); err != nil {
		t.Fatal(err)
	}
	if reported {
		t.Fatal("a transfer above the genesis was taken for the genesis")
	}
	if !reflect.DeepEqual(state.Links, before) || state.Status != StatusVerified {
		t.Fatalf("state changed %+v", state)
	}
}

// TestSPVScriptFiltersBurnEndsAuthchain ensures an authchain whose output 0 is
// an OP_RETURN ends there on script filters, as it does on regular filters.
func TestSPVScriptFiltersBurnEndsAuthchain(t *testing.T) {
	burned := func(t *testing.T, script bool) *State {
		t.Helper()
		c := newFakeChain(100)
		if script {
			withScriptFilters(c)
		}
		category := chainhash.Hash{1}
		genesis := genesisOf(1, category)
		burn := burnOf(genesis.TxHash())
		c.put(60, genesis)
		c.put(70, burn)
		state := resolveToken(t, c, category)
		if !state.Burned || state.Head() == nil || state.Head().Txid != burn.TxHash() {
			t.Fatalf("script %v: %+v", script, state)
		}
		return state
	}
	regular, script := burned(t, false), burned(t, true)
	if !reflect.DeepEqual(regular, script) {
		t.Fatalf("regular %+v\nscript %+v", regular, script)
	}
}

// TestSPVScriptFiltersReadLinkScriptOnce ensures a fresh backend reads the block
// of a stored link once to learn the script of its output 0, then follows the
// link.
func TestSPVScriptFiltersReadLinkScriptOnce(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	head := spendOf(1, chainhash.Hash{2})
	next := spendOf(2, head.TxHash())
	c.put(10, head)
	c.put(60, next)
	hash, err := c.GetBlockHash(10)
	if err != nil {
		t.Fatal(err)
	}
	state := &State{
		Category:    chainhash.Hash{1},
		Links:       []Link{{Txid: head.TxHash(), Height: 10, BlockHash: *hash}},
		ScannedTo:   10,
		ScannedHash: *hash,
	}
	c.reads = nil
	if err := NewSPVBackend(c, nil).Advance(context.Background(), []*State{state}, noSave, nil); err != nil {
		t.Fatal(err)
	}
	if c.reads[*hash] != 1 || len(c.reads) != 1 {
		t.Fatalf("block read %d times, %d blocks", c.reads[*hash], len(c.reads))
	}
	if state.Head() == nil || state.Head().Txid != next.TxHash() || state.Status != StatusVerified {
		t.Fatalf("%+v", state)
	}
}

// TestSPVRegularFiltersUseOutpointSearches ensures regular filters never ask
// for a script-filter search. A token that is found, followed, and whose
// authbase is read uses SearchSpends and SearchOutputs only.
func TestSPVRegularFiltersUseOutpointSearches(t *testing.T) {
	c := newFakeChain(100)
	if c.ScriptFilters() {
		t.Fatal("regular filters report script filters")
	}
	authbase, genesis, category := p2pkhAuthbase(t, 1, true)
	next := spendOf(2, genesis.TxHash())
	c.put(75, authbase)
	c.put(80, genesis)
	c.put(90, next)
	state := resolveToken(t, c, category)
	if state.Head() == nil || state.Head().Txid != next.TxHash() {
		t.Fatalf("%+v", state)
	}
	if pub := state.CurrentPublication(); pub == nil || pub.URIs[0] != "authbase.example" {
		t.Fatalf("publication %+v", pub)
	}
	if scriptSpendCalls[c] != 0 || categoryOutputCalls[c] != 0 {
		t.Fatalf("script spend calls %d, category calls %d", scriptSpendCalls[c], categoryOutputCalls[c])
	}
	if len(c.searches) == 0 || len(c.outputSearches) == 0 {
		t.Fatalf("searches %v, output searches %v", c.searches, c.outputSearches)
	}
}

// transferOf returns a transaction that creates an output of the category
// without being its genesis, as one that sends some of its tokens on does.
func transferOf(id int64, category chainhash.Hash) *wire.MsgTx {
	tx := spendOf(id, chainhash.Hash{0x99, byte(id)})
	tx.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}, wire.TokenData{
		CategoryID: category, Amount: 5, BitField: wire.HAS_AMOUNT,
	}))
	return tx
}

// headAt returns the state of a token at the head tx, in the block at the height,
// which is where it was scanned to, with no script, as a state from before the
// script was kept has none.
func headAt(t *testing.T, c *fakeChain, category chainhash.Hash, tx *wire.MsgTx, height int32) *State {
	t.Helper()
	hash, err := c.GetBlockHash(int64(height))
	if err != nil {
		t.Fatal(err)
	}
	return &State{
		Category:    category,
		Links:       []Link{{Txid: tx.TxHash(), Height: height, BlockHash: *hash}},
		ScannedTo:   height,
		ScannedHash: *hash,
	}
}

// advance has a backend that was just started advance the states, and returns
// how often it read each block.
func advance(t *testing.T, c *fakeChain, save func(*State), states ...*State) map[chainhash.Hash]int {
	t.Helper()
	c.reads = nil
	if err := NewSPVBackend(c, nil).Advance(context.Background(), states, save, nil); err != nil {
		t.Fatal(err)
	}
	return c.reads
}

// TestSPVScriptFiltersKeepHeadScriptsOnly ensures that on script filters each
// token has the script of its head and no other: not the authbase's, and none
// once it burned.
func TestSPVScriptFiltersKeepHeadScriptsOnly(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	authbase, genesis, published := p2pkhAuthbase(t, 1, true)
	next := spendOf(3, genesis.TxHash())
	c.put(75, authbase)
	c.put(80, genesis)
	c.put(90, next)
	burnedCategory := chainhash.Hash{2}
	burnedGenesis := genesisOf(4, burnedCategory)
	c.put(60, burnedGenesis)
	c.put(70, burnOf(burnedGenesis.TxHash()))

	pubState := &State{Category: published}
	burned := &State{Category: burnedCategory}
	resolve(t, NewSPVBackend(c, hintsFor(t, 50)), pubState, burned)
	if pub := pubState.CurrentPublication(); pub == nil || pub.URIs[0] != "authbase.example" {
		t.Fatalf("the authbase wasn't read: %+v", pubState)
	}
	if pubState.HeadScriptTx != next.TxHash() || !bytes.Equal(pubState.HeadScript, next.TxOut[0].PkScript) {
		t.Fatalf("script %x of %v kept, want that of the head %v",
			pubState.HeadScript, pubState.HeadScriptTx, next.TxHash())
	}
	if !burned.Burned || burned.HeadScript != nil || burned.HeadScriptTx != (chainhash.Hash{}) {
		t.Fatalf("a script kept for a burned token: %+v", burned)
	}
}

// TestSPVScriptFiltersHeadScriptOutlastsRestart ensures that on script filters
// the block of a token's head is read once for its script, for a state from
// before the script was kept, and not again once the state was stored, whether
// the head moved or not.
func TestSPVScriptFiltersHeadScriptOutlastsRestart(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	head := spendOf(1, chainhash.Hash{2})
	c.put(10, head)
	category := chainhash.Hash{1}
	old := headAt(t, c, category, head, 10)
	headBlock := old.ScannedHash

	store, err := NewStore(testDB(t), t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	save := func(state *State) {
		if err := store.Put(state); err != nil {
			t.Fatal(err)
		}
	}
	// restart returns the state as the store has it.
	restart := func() *State {
		all, err := store.All()
		if err != nil {
			t.Fatal(err)
		}
		return all[category]
	}

	if reads := advance(t, c, save, old); reads[headBlock] != 1 || len(reads) != 1 {
		t.Fatalf("the first pass read %v, want the head's block once", reads)
	}

	// The next start has blocks to scan, one of which moves the token on.
	c.addBlock(101)
	next := spendOf(2, head.TxHash())
	next.TxOut[0].PkScript = []byte{txscript.OP_NOP, 0x21}
	c.addBlock(102, next)
	state := restart()
	if reads := advance(t, c, save, state); len(reads) != 0 {
		t.Fatalf("blocks read for a script that was stored: %v", reads)
	}
	if state.Head().Txid != next.TxHash() || state.Status != StatusVerified {
		t.Fatalf("the token didn't move on: %+v", state)
	}

	// So has the one after it, from the head the token moved to.
	last := spendOf(3, next.TxHash())
	c.addBlock(103, last)
	state = restart()
	if reads := advance(t, c, save, state); len(reads) != 0 {
		t.Fatalf("blocks read for the script of a head that was followed: %v", reads)
	}
	if state.Head().Txid != last.TxHash() {
		t.Fatalf("the token didn't move on: %+v", state)
	}
}

// TestSPVScriptFiltersHeadScriptOfAnotherLink ensures that on script filters the
// script of a link that a reorganization took off the chain isn't taken for that
// of the head the token went back to, which is read from its block.
func TestSPVScriptFiltersHeadScriptOfAnotherLink(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	head := spendOf(1, chainhash.Hash{2})
	head.TxOut[0].PkScript = []byte{txscript.OP_NOP, 0x31}
	gone := spendOf(2, head.TxHash())
	gone.TxOut[0].PkScript = []byte{txscript.OP_NOP, 0x32}
	c.put(10, head)
	c.put(95, gone)
	state := headAt(t, c, chainhash.Hash{1}, head, 10)
	headBlock := state.ScannedHash
	advance(t, c, noSave, state)
	if state.HeadScriptTx != gone.TxHash() {
		t.Fatalf("the token isn't at the link: %+v", state)
	}

	c.replaceFrom(90, 1000)
	other := spendOf(3, head.TxHash())
	c.put(97, other)
	if reads := advance(t, c, noSave, state); reads[headBlock] != 1 || len(reads) != 1 {
		t.Fatalf("read %v, want the head's block once", reads)
	}
	if len(state.Links) != 2 || state.Head().Txid != other.TxHash() || state.HeadScriptTx != other.TxHash() {
		t.Fatalf("the token didn't follow the new chain: %+v", state)
	}
}

// TestSPVScriptFiltersHeadScriptShared ensures that on script filters a token
// without its head's script takes it from another at the same head, and is saved
// with it before the search for a spend, which fails here.
func TestSPVScriptFiltersHeadScriptShared(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	head := spendOf(1, chainhash.Hash{2})
	c.put(10, head)
	without, with := headAt(t, c, chainhash.Hash{1}, head, 10), headAt(t, c, chainhash.Hash{3}, head, 10)
	with.HeadScript, with.HeadScriptTx = head.TxOut[0].PkScript, head.TxHash()

	saved := make(map[chainhash.Hash]chainhash.Hash)
	save := func(state *State) { saved[state.Category] = state.HeadScriptTx }
	c.failAt = 11
	if err := NewSPVBackend(c, nil).Advance(context.Background(), []*State{without, with}, save, nil); err == nil {
		t.Fatal("the search didn't fail")
	}
	if len(c.reads) != 0 {
		t.Fatalf("blocks read for a script that is known: %v", c.reads)
	}
	if !bytes.Equal(without.HeadScript, head.TxOut[0].PkScript) || saved[without.Category] != head.TxHash() {
		t.Fatalf("not saved with the script: %+v", without)
	}
}

// stoppingChain stops the wallet at the first block read.
type stoppingChain struct {
	*fakeChain
	stop context.CancelFunc
}

func (c stoppingChain) GetBlock(hash *chainhash.Hash, quit <-chan struct{}) (*wire.MsgBlock, error) {
	c.stop()
	_, _ = c.fakeChain.GetBlock(hash, quit)
	return nil, errors.New("the query was cancelled")
}

// TestSPVScriptFiltersStopWhileReadingHeads ensures that on script filters a
// wallet that stops while the heads' blocks are read reads no more of them, and
// warns of none.
func TestSPVScriptFiltersStopWhileReadingHeads(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	var states []*State
	for i := range int32(5) {
		head := spendOf(int64(i)+1, chainhash.Hash{2, byte(i)})
		c.put(10+i, head)
		states = append(states, headAt(t, c, chainhash.Hash{1, byte(i)}, head, 10+i))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := NewSPVBackend(stoppingChain{c, cancel}, nil)
	logged.take()
	if err := b.Advance(ctx, states, noSave, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("the pass ended with %v", err)
	}
	if got := logged.take(); got != "" {
		t.Fatalf("logged at a stop: %s", got)
	}
	if len(c.reads) != 1 {
		t.Fatalf("%d blocks read after the stop, want 1", len(c.reads))
	}
	for _, state := range states {
		if len(state.Links) != 1 || state.HeadScriptTx != (chainhash.Hash{}) {
			t.Fatalf("a token changed: %+v", state)
		}
	}
}

// TestSPVScriptFiltersUnreadableHeadSkipped ensures that on script filters a
// head whose script can't be read holds up only the token at it: the others
// move on, and that token is left as it was, to try again at the next pass.
func TestSPVScriptFiltersUnreadableHeadSkipped(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	head := spendOf(1, chainhash.Hash{2})
	next := spendOf(2, head.TxHash())
	c.put(10, head)
	c.put(60, next)
	headBlock, err := c.GetBlockHash(10)
	if err != nil {
		t.Fatal(err)
	}
	good := &State{
		Category:    chainhash.Hash{1},
		Links:       []Link{{Txid: head.TxHash(), Height: 10, BlockHash: *headBlock}},
		ScannedTo:   10,
		ScannedHash: *headBlock,
		Status:      StatusSearching,
	}
	// A head its block doesn't hold.
	missing := spendOf(3, chainhash.Hash{4})
	missingBlock, err := c.GetBlockHash(20)
	if err != nil {
		t.Fatal(err)
	}
	bad := &State{
		Category:    chainhash.Hash{5},
		Links:       []Link{{Txid: missing.TxHash(), Height: 20, BlockHash: *missingBlock}},
		ScannedTo:   20,
		ScannedHash: *missingBlock,
		Status:      StatusSearching,
	}

	if err := NewSPVBackend(c, nil).Advance(context.Background(), []*State{good, bad}, noSave, nil); err != nil {
		t.Fatalf("a head that can't be read held up every token: %v", err)
	}
	if good.Head() == nil || good.Head().Txid != next.TxHash() || good.Status != StatusVerified || good.ScannedTo != 100 {
		t.Fatalf("the other token didn't move on: %+v", good)
	}
	if len(bad.Links) != 1 || bad.Head().Txid != missing.TxHash() || bad.Status != StatusSearching || bad.ScannedTo != 20 {
		t.Fatalf("the token at the head that can't be read changed: %+v", bad)
	}
}

// TestSPVScriptFiltersNoSearchWithoutInputs ensures that on script filters a
// pass whose heads no script filter can hold asks for no spend search.
func TestSPVScriptFiltersNoSearchWithoutInputs(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	head := spendOf(1, chainhash.Hash{2})
	head.TxOut[0].PkScript = nil
	c.put(10, head)
	hash, err := c.GetBlockHash(10)
	if err != nil {
		t.Fatal(err)
	}
	state := &State{
		Category:    chainhash.Hash{1},
		Links:       []Link{{Txid: head.TxHash(), Height: 10, BlockHash: *hash}},
		ScannedTo:   10,
		ScannedHash: *hash,
	}
	if err := NewSPVBackend(c, nil).Advance(context.Background(), []*State{state}, noSave, nil); err != nil {
		t.Fatal(err)
	}
	if scriptSpendCalls[c] != 0 {
		t.Fatalf("%d spend searches with no script to match", scriptSpendCalls[c])
	}
	if len(state.Links) != 1 || state.Status != StatusVerified || state.ScannedTo != 100 {
		t.Fatalf("%+v", state)
	}
}

// TestSPVScriptFiltersGenesisBelowRange ensures that on script filters a search
// for a genesis over a range that starts above it stops at the first block that
// creates an output of the category, which holds only transfers, rather than
// read every block with a transfer, and goes on for the other categories.
func TestSPVScriptFiltersGenesisBelowRange(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	below := chainhash.Hash{1}
	c.put(60, genesisOf(1, below))
	c.put(70, transferOf(2, below))
	c.put(80, transferOf(3, below))
	c.put(90, transferOf(4, below))
	above := chainhash.Hash{2}
	aboveGenesis := genesisOf(5, above)
	c.put(95, aboveGenesis)

	b := NewSPVBackend(c, hintsFor(t, 50))
	var reported []chainhash.Hash
	_, err := b.searchGenesisSpends(context.Background(), []wire.OutPoint{{Hash: below}, {Hash: above}}, 65, 100,
		func(spend SpendFound) []wire.OutPoint {
			if spend.Tx.TxHash() != aboveGenesis.TxHash() || spend.Height != 95 {
				t.Errorf("reported %v at %d for %v", spend.Tx.TxHash(), spend.Height, spend.OutPoint.Hash)
			}
			reported = append(reported, spend.OutPoint.Hash)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(reported, []chainhash.Hash{above}) {
		t.Fatalf("reported %v", reported)
	}
	if !slices.Equal(categoryLooked[c], []int32{70, 95}) {
		t.Fatalf("blocks read for categories %v", categoryLooked[c])
	}
}

// TestSPVScriptFiltersGenesisAfterTransferInBlock ensures that on script
// filters a genesis is found in a block that lists a transfer of its category
// before it.
func TestSPVScriptFiltersGenesisAfterTransferInBlock(t *testing.T) {
	c := withScriptFilters(newFakeChain(100))
	category := chainhash.Hash{1}
	genesis := genesisOf(1, category)
	c.put(70, transferOf(2, category), genesis)

	b := NewSPVBackend(c, hintsFor(t, 50))
	var found []*wire.MsgTx
	_, err := b.searchGenesisSpends(context.Background(), []wire.OutPoint{{Hash: category}}, 51, 100,
		func(spend SpendFound) []wire.OutPoint {
			found = append(found, spend.Tx)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].TxHash() != genesis.TxHash() {
		t.Fatalf("found %v, want the genesis %v", found, genesis.TxHash())
	}
}
