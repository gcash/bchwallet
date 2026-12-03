// Copyright (c) 2026 The bchwallet developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchwallet/wallet/txauthor"
	"github.com/gcash/bchwallet/wallet/txrules"
)

// sweepTo is the script of a payee that isn't the wallet.
var sweepTo = append(append([]byte{0x76, 0xa9, 0x14},
	bytes.Repeat([]byte{0x5a}, 20)...), 0x88, 0xac)

// checkSweep signs the sweep's transaction, checks it with the token rules and
// that it burns nothing, and that its outputs to sweepTo aren't change and the
// others are, and returns the outputs to sweepTo.
func checkSweep(t *testing.T, w *Wallet, sweep *TokenSweep,
	prevOuts map[wire.OutPoint]*wire.TxOut) []*wire.TxOut {

	t.Helper()

	tx := sweep.Tx.Tx
	spent := spentBy(t, tx, prevOuts)
	signAndVerify(t, w, tx, spent)
	if category := burnedTokens(tx, spent); category != nil {
		t.Fatalf("the sweep burns tokens of category %v", category)
	}
	if size := tx.SerializeSize(); size > txrules.MaxStandardTxSize {
		t.Fatalf("the signed sweep is %d bytes, above %d", size,
			txrules.MaxStandardTxSize)
	}
	var paid []*wire.TxOut
	for i, out := range tx.TxOut {
		toPayee := bytes.Equal(out.PkScript, sweepTo)
		if sweep.Tx.Change[i] == toPayee {
			t.Errorf("output %d, to the payee %v, has change %v", i,
				toPayee, sweep.Tx.Change[i])
		}
		if !out.TokenData.IsEmpty() && out.Value <
			int64(txrules.TokenOutputValue(out, txrules.DefaultRelayFeePerKb)) {

			t.Errorf("output %d holds tokens with %d satoshis, below the "+
				"floor", i, out.Value)
		}
		if toPayee {
			paid = append(paid, out)
		}
	}
	return paid
}

// TestSweepTokensFungible checks that a sweep of a category's fungible amount
// sends all of it in one output, from the outputs holding only fungible tokens
// and the one holding them with an NFT, which goes back as it is, and leaves the
// other category's tokens alone.
func TestSweepTokensFungible(t *testing.T) {
	w := newRegtestWallet(t)
	script := walletScript(t, w)
	category := testToken.CategoryID
	other := wire.TokenData{CategoryID: [32]byte{0x0f}, Amount: 9,
		BitField: wire.HAS_AMOUNT}
	minting := wire.TokenData{CategoryID: category, Amount: 25,
		Commitment: []byte{0x01},
		BitField: wire.HAS_AMOUNT | wire.HAS_NFT |
			wire.HAS_COMMITMENT_LENGTH | wire.MINTING}
	prevOuts := make(map[wire.OutPoint]*wire.TxOut)
	for _, out := range []*wire.TxOut{
		wire.NewTxOut(1000, script, wire.TokenData{CategoryID: category,
			Amount: 70, BitField: wire.HAS_AMOUNT}),
		wire.NewTxOut(1000, script, wire.TokenData{CategoryID: category,
			Amount: 50, BitField: wire.HAS_AMOUNT}),
		wire.NewTxOut(1000, script, minting),
		wire.NewTxOut(1000, script, other),
		wire.NewTxOut(100000, script, wire.TokenData{}),
	} {
		prevOuts[addCredit(t, w, out)] = out
	}

	sweep, err := w.SweepTokens(0, category, nil, false, sweepTo, 1,
		txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Fatal(err)
	}
	if sweep.SentFungible != 145 || sweep.LeftFungible != 0 ||
		sweep.SentNFTs != 0 || sweep.LeftNFTs != 0 {

		t.Errorf("sent %d and left %d fungible, sent %d and left %d NFTs; "+
			"want all 145 sent", sweep.SentFungible, sweep.LeftFungible,
			sweep.SentNFTs, sweep.LeftNFTs)
	}
	paid := checkSweep(t, w, sweep, prevOuts)
	if len(paid) != 1 || paid[0].TokenData.Amount != 145 ||
		paid[0].TokenData.HasNFT() {

		t.Fatalf("paid %v, want one output of 145 fungible tokens", paid)
	}

	var nftBack bool
	for i, out := range sweep.Tx.Tx.TxOut {
		token := &out.TokenData
		switch {
		case token.CategoryID == other.CategoryID:
			t.Errorf("output %d holds the other category's tokens", i)
		case token.HasNFT():
			nftBack = sweep.Tx.Change[i] && !token.HasAmount() &&
				token.GetCapability() == wire.MINTING &&
				bytes.Equal(token.Commitment, minting.Commitment)
		}
	}
	if !nftBack {
		t.Error("the minting NFT didn't come back as it was")
	}
	for _, in := range sweep.Tx.Tx.TxIn {
		if prevOuts[in.PreviousOutPoint].TokenData.CategoryID ==
			other.CategoryID {

			t.Error("the sweep spends the other category's output")
		}
	}
}

// TestSweepTokensUnconfirmed checks that a sweep spends tokens that came in a
// transaction not yet mined, as SweepTokens asks with no confirmations, so that
// tokens just received can be sent on, and that one asking for a confirmation
// leaves them.
func TestSweepTokensUnconfirmed(t *testing.T) {
	w := newRegtestWallet(t)
	script := walletScript(t, w)
	category := testToken.CategoryID
	prevOuts := make(map[wire.OutPoint]*wire.TxOut)
	unmined := wire.NewTxOut(1000, script, wire.TokenData{CategoryID: category,
		Amount: 30, BitField: wire.HAS_AMOUNT})
	// It spends an outpoint of its own, as the mined credits all spend the
	// null one, which would make it a double spend that the store drops.
	rec := insertTx(t, w, &wire.MsgTx{
		Version: wire.TxVersion,
		TxIn: []*wire.TxIn{{PreviousOutPoint: wire.OutPoint{
			Hash: chainhash.Hash{0x77}}}},
		TxOut: []*wire.TxOut{unmined},
	}, nil, 0)
	prevOuts[wire.OutPoint{Hash: rec.Hash}] = unmined
	plain := wire.NewTxOut(100000, script, wire.TokenData{})
	prevOuts[addCredit(t, w, plain)] = plain

	if _, err := w.SweepTokens(0, category, nil, false, sweepTo, 1,
		txrules.DefaultRelayFeePerKb); err == nil {

		t.Error("a sweep asking for a confirmation sent tokens not mined")
	}
	sweep, err := w.SweepTokens(0, category, nil, false, sweepTo, 0,
		txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Fatal(err)
	}
	if sweep.SentFungible != 30 || sweep.LeftFungible != 0 {
		t.Errorf("sent %d, left %d; want the 30 not mined sent",
			sweep.SentFungible, sweep.LeftFungible)
	}
	checkSweep(t, w, sweep, prevOuts)
}

// TestSweepTokensNFTs checks that a sweep of a category's NFTs sends each in
// an output of its own, all of them in the order TokenBalances lists them or
// those named in their order, and that the fungible tokens held with them come
// back.
func TestSweepTokensNFTs(t *testing.T) {
	w := newRegtestWallet(t)
	script := walletScript(t, w)
	category := testToken.CategoryID
	nft := func(commitment byte, amount uint64) wire.TokenData {
		token := wire.TokenData{CategoryID: category,
			Commitment: []byte{commitment},
			BitField:   wire.HAS_NFT | wire.HAS_COMMITMENT_LENGTH}
		if amount > 0 {
			token.Amount = amount
			token.BitField |= wire.HAS_AMOUNT
		}
		return token
	}
	prevOuts := make(map[wire.OutPoint]*wire.TxOut)
	var held []wire.OutPoint
	for _, token := range []wire.TokenData{nft(1, 0), nft(2, 7), nft(3, 0)} {
		out := wire.NewTxOut(1000, script, token)
		op := addCredit(t, w, out)
		prevOuts[op] = out
		held = append(held, op)
	}
	bch := wire.NewTxOut(100000, script, wire.TokenData{})
	prevOuts[addCredit(t, w, bch)] = bch

	bals, err := w.TokenBalances(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	var listed [][]byte
	for _, n := range bals[0].NFTs {
		listed = append(listed, n.Commitment)
	}
	sortBytes(listed)

	// The commitments paid, sorted, as the change output's random
	// position can move the payee's outputs.
	commitments := func(outs []*wire.TxOut) [][]byte {
		var got [][]byte
		for _, out := range outs {
			if !out.TokenData.HasNFT() || out.TokenData.HasAmount() {
				t.Errorf("paid %v, want an NFT alone", out.TokenData)
			}
			got = append(got, out.TokenData.Commitment)
		}
		sortBytes(got)
		return got
	}

	sweep, err := w.SweepTokens(0, category, nil, true, sweepTo, 1,
		txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Fatal(err)
	}
	paid := checkSweep(t, w, sweep, prevOuts)
	if sweep.SentNFTs != 3 || sweep.LeftNFTs != 0 ||
		fmt.Sprint(commitments(paid)) != fmt.Sprint(listed) {

		t.Errorf("sent %d, left %d, paid %x; want all 3 listed, %x",
			sweep.SentNFTs, sweep.LeftNFTs, commitments(paid), listed)
	}
	var fungibleBack uint64
	for i, out := range sweep.Tx.Tx.TxOut {
		if sweep.Tx.Change[i] && out.TokenData.HasAmount() {
			fungibleBack += out.TokenData.Amount
		}
	}
	if fungibleBack != 7 {
		t.Errorf("%d fungible tokens back, want the 7 held with an NFT",
			fungibleBack)
	}

	// Two named.
	sweep, err = w.SweepTokens(0, category,
		[]wire.OutPoint{held[2], held[0]}, false, sweepTo, 1,
		txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Fatal(err)
	}
	paid = checkSweep(t, w, sweep, prevOuts)
	if sweep.SentNFTs != 2 || sweep.LeftNFTs != 0 ||
		fmt.Sprintf("%x", commitments(paid)) != "[01 03]" {

		t.Errorf("sent %d, left %d, paid %x; want 01 and 03",
			sweep.SentNFTs, sweep.LeftNFTs, commitments(paid))
	}
}

// TestSweepTokensTooMany checks that a sweep of more outputs with tokens than
// fit in one standard transaction sends as many as fit, says what it leaves,
// and that one more would not fit, for the fungible amount and for NFTs.
func TestSweepTokensTooMany(t *testing.T) {
	if testing.Short() {
		t.Skip("records 1600 outputs")
	}
	w := newRegtestWallet(t)
	script := walletScript(t, w)
	category := testToken.CategoryID
	other := chainhash.Hash{0x0e}
	prevOuts := make(map[wire.OutPoint]*wire.TxOut)
	var nfts []wire.OutPoint
	const n = 800
	for i := 0; i < n; i++ {
		out := wire.NewTxOut(1000, script, wire.TokenData{
			CategoryID: category, Amount: uint64(i + 1),
			BitField: wire.HAS_AMOUNT})
		prevOuts[addCredit(t, w, out)] = out
		nftOut := wire.NewTxOut(1000, script, wire.TokenData{
			CategoryID: other, Commitment: []byte{byte(i), byte(i >> 8)},
			BitField: wire.HAS_NFT | wire.HAS_COMMITMENT_LENGTH})
		op := addCredit(t, w, nftOut)
		prevOuts[op] = nftOut
		nfts = append(nfts, op)
	}
	bch := wire.NewTxOut(10000000, script, wire.TokenData{})
	prevOuts[addCredit(t, w, bch)] = bch

	sweep, err := w.SweepTokens(0, category, nil, false, sweepTo, 1,
		txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Fatal(err)
	}
	const total = n * (n + 1) / 2
	if sweep.SentFungible == 0 || sweep.LeftFungible == 0 ||
		sweep.SentFungible+sweep.LeftFungible != total {

		t.Errorf("sent %d and left %d of %d", sweep.SentFungible,
			sweep.LeftFungible, total)
	}
	paid := checkSweep(t, w, sweep, prevOuts)
	if len(paid) != 1 || paid[0].TokenData.Amount != sweep.SentFungible {
		t.Errorf("paid %v, want %d tokens", paid, sweep.SentFungible)
	}
	// The largest went, so the m left are the smallest, 1 to m.
	var spentTokens uint64
	for _, in := range sweep.Tx.Tx.TxIn {
		if prevOuts[in.PreviousOutPoint].TokenData.CategoryID == category {
			spentTokens++
		}
	}
	m := uint64(n) - spentTokens
	if sweep.LeftFungible != m*(m+1)/2 {
		t.Errorf("left %d in %d outputs, want the smallest, %d",
			sweep.LeftFungible, m, m*(m+1)/2)
	}
	_, err = w.CreateUnsignedTx(0, []*wire.TxOut{
		wire.NewTxOut(0, sweepTo, wire.TokenData{CategoryID: category,
			Amount: sweep.SentFungible + 1, BitField: wire.HAS_AMOUNT}),
	}, nil, 1, txrules.DefaultRelayFeePerKb)
	var tooLarge txauthor.TooLargeError
	if !errors.As(err, &tooLarge) {
		t.Errorf("one token more than the sweep sent: got %v, want it "+
			"too large", err)
	} else if !tooLarge.Tokens || strings.Contains(err.Error(), "BCH") {
		t.Errorf("a token send too large says %q, of tokens %v; want no "+
			"BCH amount", err, tooLarge.Tokens)
	}

	sweep, err = w.SweepTokens(0, other, nil, true, sweepTo, 1,
		txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Fatal(err)
	}
	if sweep.SentNFTs == 0 || sweep.LeftNFTs == 0 ||
		sweep.SentNFTs+sweep.LeftNFTs != n {

		t.Errorf("sent %d and left %d of %d NFTs", sweep.SentNFTs,
			sweep.LeftNFTs, n)
	}
	paid = checkSweep(t, w, sweep, prevOuts)
	if len(paid) != sweep.SentNFTs {
		t.Errorf("paid %d outputs for %d NFTs", len(paid), sweep.SentNFTs)
	}
	listed := append([]wire.OutPoint(nil), nfts...)
	sort.Slice(listed, func(i, j int) bool {
		return outPointLess(&listed[i], &listed[j])
	})
	checkFirstSpent(t, sweep, listed)

	// Named, the first named go.
	reversed := make([]wire.OutPoint, n)
	for i := range nfts {
		reversed[n-1-i] = nfts[i]
	}
	sweep, err = w.SweepTokens(0, other, reversed, false, sweepTo, 1,
		txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Fatal(err)
	}
	if sweep.SentNFTs == 0 || sweep.SentNFTs+sweep.LeftNFTs != n {
		t.Errorf("sent %d and left %d of %d named NFTs", sweep.SentNFTs,
			sweep.LeftNFTs, n)
	}
	checkSweep(t, w, sweep, prevOuts)
	checkFirstSpent(t, sweep, reversed)
	named := make([]*wire.OutPoint, sweep.SentNFTs+1)
	outputs := make([]*wire.TxOut, sweep.SentNFTs+1)
	for i := range named {
		named[i] = &nfts[i]
		outputs[i] = wire.NewTxOut(0, sweepTo,
			wire.TokenData{CategoryID: other})
	}
	_, err = w.CreateUnsignedTx(0, outputs, named, 1,
		txrules.DefaultRelayFeePerKb)
	if !errors.As(err, &tooLarge) || !tooLarge.Tokens {
		t.Errorf("one NFT more than the sweep sent: got %v, want it too "+
			"large, of tokens", err)
	}

	// A send of BCH alone too large still says the most it can send.
	tooMuch := wire.NewTxOut(0, sweepTo, wire.TokenData{})
	for i := 0; i < 800; i++ {
		// Values apart, as addCredit records the same transaction once.
		addCredit(t, w, wire.NewTxOut(int64(10000+i), script, wire.TokenData{}))
	}
	tooMuch.Value = 800*10000 + 9000000
	_, err = w.CreateUnsignedTx(0, []*wire.TxOut{tooMuch}, nil, 1,
		txrules.DefaultRelayFeePerKb)
	if !errors.As(err, &tooLarge) || tooLarge.Tokens ||
		!strings.Contains(err.Error(), "BCH") {

		t.Errorf("a BCH send too large: got %v, of tokens %v; want the "+
			"most it can send in BCH", err, tooLarge.Tokens)
	}
}

// checkFirstSpent checks that the NFTs of order a sweep spends are the first
// it sent, those before the rest.
func checkFirstSpent(t *testing.T, sweep *TokenSweep, order []wire.OutPoint) {
	t.Helper()

	spent := make(map[wire.OutPoint]bool)
	for _, in := range sweep.Tx.Tx.TxIn {
		spent[in.PreviousOutPoint] = true
	}
	for i, op := range order {
		if spent[op] != (i < sweep.SentNFTs) {
			t.Errorf("NFT %d of %d spent %v, with %d sent", i,
				len(order), spent[op], sweep.SentNFTs)
			return
		}
	}
}

// sortBytes sorts commitments.
func sortBytes(b [][]byte) {
	sort.Slice(b, func(i, j int) bool {
		return bytes.Compare(b[i], b[j]) < 0
	})
}

// TestSweepTokensErrors checks the sweeps SweepTokens refuses.
func TestSweepTokensErrors(t *testing.T) {
	w := newRegtestWallet(t)
	script := walletScript(t, w)
	category := testToken.CategoryID
	nftOnly := addCredit(t, w, wire.NewTxOut(1000, script, wire.TokenData{
		CategoryID: category, BitField: wire.HAS_NFT}))
	addCredit(t, w, wire.NewTxOut(100000, script, wire.TokenData{}))
	unknown := wire.OutPoint{Hash: chainhash.Hash{9}}

	tests := []struct {
		name     string
		category chainhash.Hash
		nfts     []wire.OutPoint
		all      bool
	}{
		{"no fungible tokens", category, nil, false},
		{"no NFTs of the category", chainhash.Hash{1}, nil, true},
		{"an unknown NFT", category, []wire.OutPoint{unknown}, false},
		{"an NFT twice", category, []wire.OutPoint{nftOnly, nftOnly}, false},
	}
	for _, test := range tests {
		_, err := w.SweepTokens(0, test.category, test.nfts, test.all,
			sweepTo, 1, txrules.DefaultRelayFeePerKb)
		if !errors.Is(err, ErrTokenSend) {
			t.Errorf("%s: got %v, want ErrTokenSend", test.name, err)
		}
	}
}
