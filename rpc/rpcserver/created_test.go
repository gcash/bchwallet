// Copyright (c) 2026 The bchwallet developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcserver

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/gcash/bchd/chaincfg"
	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/txscript"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchutil"
	"github.com/gcash/bchutil/hdkeychain"
	pb "github.com/gcash/bchwallet/rpc/walletrpc"
	"github.com/gcash/bchwallet/waddrmgr"
	"github.com/gcash/bchwallet/wallet"
	"github.com/gcash/bchwallet/walletdb"
	"github.com/gcash/bchwallet/wtxmgr"
)

// createdWallet returns the server of a regtest wallet that holds outs, paid to
// one of its addresses, with a chain backend at height 10, and that address's
// script.
func createdWallet(t *testing.T, outs []*wire.TxOut) (*walletServer, []byte) {
	t.Helper()
	seed, err := hdkeychain.GenerateSeed(hdkeychain.MinSeedBytes)
	if err != nil {
		t.Fatal(err)
	}
	params := &chaincfg.RegressionNetParams
	loader := wallet.NewLoader(params, t.TempDir(), true, 250)
	w, err := loader.CreateNewWallet([]byte("public"), []byte("private"), seed, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := loader.UnloadWallet(); err != nil {
			t.Error(err)
		}
	})
	addr, err := w.CurrentAddress(0, waddrmgr.KeyScopeBIP0044)
	if err != nil {
		t.Fatal(err)
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatal(err)
	}
	block := &wtxmgr.BlockMeta{
		Block: wtxmgr.Block{Hash: chainhash.Hash{1}, Height: 1},
		Time:  time.Unix(1700000000, 0),
	}
	err = walletdb.Update(w.Database(), func(dbtx walletdb.ReadWriteTx) error {
		ns := dbtx.ReadWriteBucket(txmgrNamespace)
		for i, out := range outs {
			tx := wire.NewMsgTx(wire.TxVersion)
			tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{
				Hash:  chainhash.Hash{byte(i), byte(i >> 8), 0xcc},
				Index: uint32(i),
			}, nil))
			tx.AddTxOut(wire.NewTxOut(out.Value, script, out.TokenData))
			rec, err := wtxmgr.NewTxRecordFromMsgTx(tx, time.Now())
			if err != nil {
				return err
			}
			if err := w.TxStore.InsertTx(ns, rec, block); err != nil {
				return err
			}
			if err := w.TxStore.AddCredit(ns, rec, block, 0, false); err != nil {
				return err
			}
		}
		return w.Manager.SetSyncedTo(dbtx.ReadWriteBucket(addrmgrNamespace),
			&waddrmgr.BlockStamp{Height: 10, Hash: chainhash.Hash{10}, Timestamp: time.Now()})
	})
	if err != nil {
		t.Fatal(err)
	}
	w.SynchronizeRPC(&fakeChain{height: 10})
	s := &walletServer{}
	s.wallet.Store(w)
	return s, script
}

// strangerAddress returns a regtest address the wallet doesn't hold, in its
// token-aware form if tokenAware is true.
func strangerAddress(t *testing.T, tokenAware bool) string {
	t.Helper()
	addr, err := bchutil.NewAddressPubKeyHash(bytes.Repeat([]byte{0x5a}, 20),
		&chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatal(err)
	}
	return addr.EncodeCashAddress(tokenAware)
}

// checkCreatedOutputs checks that created describes the outputs of the
// serialized transaction, in its order, and returns the transaction.
func checkCreatedOutputs(t *testing.T, serialized []byte,
	created []*pb.CreatedOutput) *wire.MsgTx {

	t.Helper()
	var tx wire.MsgTx
	if err := tx.BchDecode(bytes.NewReader(serialized), wire.ProtocolVersion,
		wire.BaseEncoding); err != nil {
		t.Fatal(err)
	}
	if len(created) != len(tx.TxOut) {
		t.Fatalf("%d outputs described, the transaction has %d",
			len(created), len(tx.TxOut))
	}
	params := &chaincfg.RegressionNetParams
	for i, out := range tx.TxOut {
		c := created[i]
		if c.Amount != out.Value {
			t.Errorf("output %d: described with %d satoshis, has %d", i,
				c.Amount, out.Value)
		}
		addr, err := bchutil.DecodeAddress(c.Address, params)
		if err != nil {
			t.Errorf("output %d: address %q: %v", i, c.Address, err)
			continue
		}
		script, err := txscript.PayToAddrScript(addr)
		if err != nil || !bytes.Equal(script, out.PkScript) {
			t.Errorf("output %d: address %s doesn't pay its script", i,
				c.Address)
		}
		aware, ok := addr.(bchutil.TokenAwareAddress)
		if hasTokens := !out.TokenData.IsEmpty(); !ok ||
			aware.IsTokenAware() != hasTokens {

			t.Errorf("output %d, with tokens %v: address %s isn't in the "+
				"form for it", i, hasTokens, c.Address)
		}
		want := marshalTokenData(&out.TokenData)
		got := c.Token
		switch {
		case want == nil && got != nil, want != nil && got == nil:
			t.Errorf("output %d: described with tokens %v, has %v", i,
				got, want)
		case want != nil && (got.Category != want.Category ||
			got.Amount != want.Amount || got.HasNft != want.HasNft ||
			got.Capability != want.Capability ||
			!bytes.Equal(got.Commitment, want.Commitment)):

			t.Errorf("output %d: described with tokens %v, has %v", i,
				got, want)
		}
	}
	return &tx
}

// TestCreateTransactionOutputs checks that CreateTransaction describes each
// output of the transaction it returns, as the transaction has it, and which
// are change: the BCH change and the token change, the NFT whose output was
// spent for its fungible tokens among them, and not the output asked for.
func TestCreateTransactionOutputs(t *testing.T) {
	category := chainhash.Hash{0xca, 0x7e}
	s, _ := createdWallet(t, []*wire.TxOut{
		wire.NewTxOut(1000, nil, wire.TokenData{CategoryID: category,
			Amount: 40, BitField: wire.HAS_AMOUNT}),
		wire.NewTxOut(1000, nil, wire.TokenData{CategoryID: category,
			Amount: 25, Commitment: []byte{0x01},
			BitField: wire.HAS_AMOUNT | wire.HAS_NFT |
				wire.HAS_COMMITMENT_LENGTH | wire.MINTING}),
		wire.NewTxOut(1000000, nil, wire.TokenData{}),
	})
	to := strangerAddress(t, true)

	// The token outputs' 2000 satoshis don't cover the three outputs with
	// tokens, so the plain coin is spent too and its change comes back.
	// The change lands in a random place among the outputs, so it's tried
	// in several, which the places seen show.
	places := make(map[int]bool)
	for i := 0; i < 20; i++ {
		resp, err := s.CreateTransaction(context.Background(),
			&pb.CreateTransactionRequest{
				Outputs: []*pb.CreateTransactionRequest_Output{{
					Address: to,
					Token: &pb.CreateTransactionRequest_TokenOutput{
						Category: category.String(),
						Amount:   50,
					},
				}},
				RequiredConfirmations: 1,
			})
		if err != nil {
			t.Fatal(err)
		}
		tx := checkCreatedOutputs(t, resp.SerializedTransaction, resp.Outputs)

		var asked, fungibleChange, nftChange, bchChange int
		for j, c := range resp.Outputs {
			switch {
			case c.Address == to:
				asked++
				if c.Change || c.Token == nil || c.Token.Amount != 50 {
					t.Errorf("output %d, the one asked for: %v", j, c)
				}
			case !c.Change:
				t.Errorf("output %d, %v, isn't asked for or change", j, c)
			case c.Token == nil:
				bchChange++
				places[j] = true
			case c.Token.HasNft:
				nftChange++
				if c.Token.Capability != pb.TokenData_MINTING ||
					c.Token.Amount != 0 {
					t.Errorf("output %d: the NFT back as %v", j, c.Token)
				}
			default:
				fungibleChange++
				if c.Token.Amount != 15 {
					t.Errorf("output %d: %d tokens back, want 15", j,
						c.Token.Amount)
				}
			}
		}
		if asked != 1 || fungibleChange != 1 || nftChange != 1 ||
			bchChange != 1 || len(tx.TxOut) != 4 {

			t.Fatalf("outputs: %d asked for, %d fungible change, %d NFT "+
				"change, %d BCH change, of %d", asked, fungibleChange,
				nftChange, bchChange, len(tx.TxOut))
		}
	}
	// Of 4 places, 20 tries see fewer than 2 about once in 10^11.
	if len(places) < 2 {
		t.Errorf("the BCH change was always at %v; want it tried in more "+
			"than one place", places)
	}
}

// TestCreatedOutputsChange checks the change marks where they're easiest to get
// wrong: a payment to the wallet's own address, which is asked for and not
// change though the wallet keeps it, and a payment that leaves no change.
func TestCreatedOutputsChange(t *testing.T) {
	category := chainhash.Hash{0xca, 0x7e}
	s, _ := createdWallet(t, []*wire.TxOut{
		wire.NewTxOut(1000, nil, wire.TokenData{CategoryID: category,
			Amount: 40, BitField: wire.HAS_AMOUNT}),
		wire.NewTxOut(100000, nil, wire.TokenData{}),
	})
	ctx := context.Background()
	own, err := s.CurrentAddress(ctx, &pb.CurrentAddressRequest{TokenAware: true})
	if err != nil {
		t.Fatal(err)
	}

	// 15 of the 40 tokens to the wallet's own address: that output is the
	// one asked for, and the 25 back, and the BCH, are change.
	resp, err := s.CreateTransaction(ctx, &pb.CreateTransactionRequest{
		Outputs: []*pb.CreateTransactionRequest_Output{{
			Address: own.Address,
			Token: &pb.CreateTransactionRequest_TokenOutput{
				Category: category.String(), Amount: 15},
		}},
		RequiredConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	checkCreatedOutputs(t, resp.SerializedTransaction, resp.Outputs)
	var asked, change int
	for i, c := range resp.Outputs {
		if !c.Change {
			asked++
			if c.Token == nil || c.Token.Amount != 15 {
				t.Errorf("output %d, the one asked for: %v", i, c)
			}
			continue
		}
		change++
		if c.Token != nil && c.Token.Amount != 25 {
			t.Errorf("output %d: %d tokens back, want 25", i, c.Token.Amount)
		}
	}
	if asked != 1 || change != 2 {
		t.Errorf("to its own address: %d asked for, %d change; want 1 and 2",
			asked, change)
	}

	// BCH that leaves less than dust over the fee leaves no change: the one
	// output is the one asked for.
	to := strangerAddress(t, false)
	resp, err = s.CreateTransaction(ctx, &pb.CreateTransactionRequest{
		Outputs: []*pb.CreateTransactionRequest_Output{{
			Address: to, Amount: 100000 - 300}},
		RequiredConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	tx := checkCreatedOutputs(t, resp.SerializedTransaction, resp.Outputs)
	if len(tx.TxOut) != 1 || resp.Outputs[0].Change ||
		resp.Outputs[0].Address != to {

		t.Errorf("a send with no change: %v", resp.Outputs)
	}
}

// TestSweepAccountOutputs checks that SweepAccount describes its one output,
// which isn't change.
func TestSweepAccountOutputs(t *testing.T) {
	s, _ := createdWallet(t, []*wire.TxOut{
		wire.NewTxOut(50000, nil, wire.TokenData{}),
		wire.NewTxOut(70000, nil, wire.TokenData{}),
	})
	to := strangerAddress(t, false)
	resp, err := s.SweepAccount(context.Background(),
		&pb.SweepAccountRequest{SweepToAddress: to})
	if err != nil {
		t.Fatal(err)
	}
	checkCreatedOutputs(t, resp.SerializedTransaction, resp.Outputs)
	if len(resp.Outputs) != 1 || resp.Outputs[0].Change ||
		resp.Outputs[0].Address != to ||
		resp.Outputs[0].Amount != resp.TotalAmount {

		t.Errorf("sweep outputs %v, want one of %d to %s", resp.Outputs,
			resp.TotalAmount, to)
	}
}
