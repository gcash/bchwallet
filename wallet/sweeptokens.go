// Copyright (c) 2026 The bchwallet developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wallet

import (
	"errors"
	"fmt"
	"sort"

	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchutil"
	"github.com/gcash/bchwallet/wallet/txauthor"
	"github.com/gcash/bchwallet/walletdb"
	"github.com/gcash/bchwallet/wtxmgr"
)

// TokenSweep is a transaction that sends as much of a token as fits in one
// standard transaction, and what it sends and leaves.
type TokenSweep struct {
	Tx *txauthor.AuthoredTx

	// The fungible amount and the number of NFTs it sends, and those it
	// leaves, as more than fit in one transaction, for another send.
	SentFungible uint64
	SentNFTs     int
	LeftFungible uint64
	LeftNFTs     int
}

// SweepTokens creates an unsigned transaction that sends to script as much of
// the account's tokens of category as fits in one standard transaction: all
// its fungible amount if nfts is empty and allNFTs is false, and otherwise its
// NFTs, those held by the outpoints of nfts, in their order, or all of them if
// allNFTs is true, in the order TokenBalances lists them.
//
// The fungible amount comes from the outputs holding only fungible tokens,
// largest first, and then from those holding them with an NFT, which goes back
// to the wallet, as CreateUnsignedTx takes them.  The NFTs go each in an output
// of its own, and the fungible tokens their outputs hold go back to the wallet.
// The send is built by CreateUnsignedTx, so its rules hold: every output with
// tokens carries txrules.TokenOutputValue, the BCH that the token outputs hold
// pays the fee before plain coins do, and every token not sent returns.  When
// all don't fit, as many of the outputs holding the tokens as fit are spent,
// in that order, and the rest are left.
func (w *Wallet) SweepTokens(account uint32, category chainhash.Hash,
	nfts []wire.OutPoint, allNFTs bool, script []byte, minconf int32,
	satPerKb bchutil.Amount) (*TokenSweep, error) {

	credits, err := w.categoryCredits(account, category, minconf)
	if err != nil {
		return nil, err
	}

	var build func(n int) ([]*wire.TxOut, []*wire.OutPoint)
	var count int
	var fungibleBefore []uint64 // the fungible amount of the first n credits
	sendNFTs := allNFTs || len(nfts) > 0
	if sendNFTs {
		if allNFTs {
			nfts = nil
			for i := range credits {
				if credits[i].TokenData.HasNFT() {
					nfts = append(nfts, credits[i].OutPoint)
				}
			}
			sort.Slice(nfts, func(i, j int) bool {
				return outPointLess(&nfts[i], &nfts[j])
			})
		}
		if len(nfts) == 0 {
			return nil, fmt.Errorf("%w: the account holds no NFT of "+
				"category %v", ErrTokenSend, category)
		}
		count = len(nfts)
		build = func(n int) ([]*wire.TxOut, []*wire.OutPoint) {
			outputs := make([]*wire.TxOut, n)
			named := make([]*wire.OutPoint, n)
			for i := 0; i < n; i++ {
				outputs[i] = wire.NewTxOut(0, script,
					wire.TokenData{CategoryID: category})
				named[i] = &nfts[i]
			}
			return outputs, named
		}
	} else {
		// In the order spendTokens takes them, so that asking for the
		// amount of the first n spends those n.
		var fungible, withNFT []*wtxmgr.Credit
		for i := range credits {
			credit := &credits[i]
			switch {
			case !credit.TokenData.HasAmount():
			case credit.TokenData.HasNFT():
				withNFT = append(withNFT, credit)
			default:
				fungible = append(fungible, credit)
			}
		}
		sortLargestTokens(fungible)
		sortLargestTokens(withNFT)
		ordered := append(fungible, withNFT...)
		if len(ordered) == 0 {
			return nil, fmt.Errorf("%w: the account holds no fungible "+
				"tokens of category %v", ErrTokenSend, category)
		}
		fungibleBefore = make([]uint64, len(ordered)+1)
		for i, credit := range ordered {
			fungibleBefore[i+1] = min(fungibleBefore[i]+
				credit.TokenData.Amount, wire.MAX_FT_AMOUNT)
		}
		count = len(ordered)
		build = func(n int) ([]*wire.TxOut, []*wire.OutPoint) {
			return []*wire.TxOut{wire.NewTxOut(0, script, wire.TokenData{
				CategoryID: category,
				Amount:     fungibleBefore[n],
				BitField:   wire.HAS_AMOUNT,
			})}, nil
		}
	}

	// try returns the send of the first n, or nil if it's too large.
	try := func(n int) (*txauthor.AuthoredTx, error) {
		outputs, named := build(n)
		tx, err := w.CreateUnsignedTx(account, outputs, named, minconf,
			satPerKb)
		var tooLarge txauthor.TooLargeError
		if errors.As(err, &tooLarge) {
			return nil, nil
		}
		return tx, err
	}

	// All of them, as is usual, or else the most that fit, found by
	// halving: a send of more outputs is larger, but for the plain coins
	// that pay the fee, which the BCH of more token outputs can spare, so
	// the most found is one that fits, if not always the very most.
	tx, err := try(count)
	if err != nil {
		return nil, err
	}
	sent := count
	if tx == nil {
		lo, hi := 0, count // lo fits, or is 0; hi doesn't
		var best *txauthor.AuthoredTx
		for hi-lo > 1 {
			mid := lo + (hi-lo)/2
			t, err := try(mid)
			if err != nil {
				return nil, err
			}
			if t != nil {
				lo, best = mid, t
			} else {
				hi = mid
			}
		}
		if best == nil {
			return nil, fmt.Errorf("%w: not even one output holding "+
				"the tokens fits in one transaction with its fee",
				ErrTokenSend)
		}
		tx, sent = best, lo
	}

	sweep := &TokenSweep{Tx: tx}
	if sendNFTs {
		sweep.SentNFTs = sent
		sweep.LeftNFTs = count - sent
	} else {
		sweep.SentFungible = fungibleBefore[sent]
		sweep.LeftFungible = fungibleBefore[count] - fungibleBefore[sent]
	}
	return sweep, nil
}

// categoryCredits returns the account's unspent outputs holding tokens of
// category that a send with minconf confirmations can spend.
func (w *Wallet) categoryCredits(account uint32, category chainhash.Hash,
	minconf int32) ([]wtxmgr.Credit, error) {

	tip := w.ChainTip()
	ticks := w.TickSchedule(&tip)
	var credits []wtxmgr.Credit
	err := walletdb.View(w.db, func(dbtx walletdb.ReadTx) error {
		eligible, err := w.findEligibleTokenOutputs(dbtx, account,
			minconf, ticks)
		if err != nil {
			return err
		}
		for _, credit := range eligible {
			if chainhash.Hash(credit.TokenData.CategoryID) == category {
				credits = append(credits, credit)
			}
		}
		return nil
	})
	return credits, err
}
