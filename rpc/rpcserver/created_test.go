// Copyright (c) 2026 The bchwallet developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package rpcserver

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strconv"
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
	"github.com/gcash/bchwallet/wallet/txauthor"
	"github.com/gcash/bchwallet/wallet/txrules"
	"github.com/gcash/bchwallet/walletdb"
	"github.com/gcash/bchwallet/wtxmgr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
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

// TestSweepTokens checks that SweepTokens sends a category's fungible amount,
// or the NFTs named, or all of them when asked, to a token-aware address,
// describes its outputs, says what it sent and left, and refuses what it can't
// do, an NFT sweep naming none among it.
func TestSweepTokens(t *testing.T) {
	category := chainhash.Hash{0xca, 0x7e}
	s, _ := createdWallet(t, []*wire.TxOut{
		wire.NewTxOut(1000, nil, wire.TokenData{CategoryID: category,
			Amount: 40, BitField: wire.HAS_AMOUNT}),
		wire.NewTxOut(1000, nil, wire.TokenData{CategoryID: category,
			Amount: 25, Commitment: []byte{0x01},
			BitField: wire.HAS_AMOUNT | wire.HAS_NFT |
				wire.HAS_COMMITMENT_LENGTH}),
		wire.NewTxOut(1000000, nil, wire.TokenData{}),
	})
	ctx := context.Background()
	to := strangerAddress(t, true)

	// The NFT's outpoint, as the client finds it.
	bals, err := s.TokenBalances(ctx, &pb.TokenBalancesRequest{})
	if err != nil || len(bals.Balances) != 1 || len(bals.Balances[0].Nfts) != 1 {
		t.Fatalf("balances %v, %v", bals, err)
	}
	nft := bals.Balances[0].Nfts[0]

	resp, err := s.SweepTokens(ctx, &pb.SweepTokensRequest{
		SweepToAddress: to,
		Category:       category.String(),
		Kind:           pb.SweepTokensRequest_FUNGIBLE,
	})
	if err != nil {
		t.Fatal(err)
	}
	checkCreatedOutputs(t, resp.SerializedTransaction, resp.Outputs)
	if resp.SentFungible != 65 || resp.LeftFungible != 0 ||
		resp.SentNfts != 0 || resp.LeftNfts != 0 {

		t.Errorf("fungible sweep sent %d, left %d; want 65 sent",
			resp.SentFungible, resp.LeftFungible)
	}
	var paid []*pb.CreatedOutput
	for _, c := range resp.Outputs {
		if c.Address == to {
			paid = append(paid, c)
		}
	}
	if len(paid) != 1 || paid[0].Change || paid[0].Token.Amount != 65 ||
		paid[0].Token.HasNft {

		t.Errorf("fungible sweep paid %v", paid)
	}

	resp, err = s.SweepTokens(ctx, &pb.SweepTokensRequest{
		SweepToAddress: to,
		Category:       category.String(),
		Kind:           pb.SweepTokensRequest_NFTS,
		Nfts: []*pb.SweepTokensRequest_OutPoint{{
			TransactionHash: nft.TransactionHash,
			OutputIndex:     nft.OutputIndex,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	checkCreatedOutputs(t, resp.SerializedTransaction, resp.Outputs)
	paid = paid[:0]
	var fungibleBack uint64
	for _, c := range resp.Outputs {
		switch {
		case c.Address == to:
			paid = append(paid, c)
		case c.Token != nil:
			fungibleBack += c.Token.Amount
		}
	}
	if resp.SentNfts != 1 || len(paid) != 1 || !paid[0].Token.HasNft ||
		paid[0].Token.Amount != 0 || fungibleBack != 25 {

		t.Errorf("NFT sweep sent %d, paid %v, %d fungible back",
			resp.SentNfts, paid, fungibleBack)
	}

	resp, err = s.SweepTokens(ctx, &pb.SweepTokensRequest{
		SweepToAddress: to,
		Category:       category.String(),
		Kind:           pb.SweepTokensRequest_NFTS,
		AllNfts:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.SentNfts != 1 || resp.LeftNfts != 0 {
		t.Errorf("sweep of all NFTs sent %d, left %d; want the one sent",
			resp.SentNfts, resp.LeftNfts)
	}

	refused := []struct {
		name string
		req  *pb.SweepTokensRequest
	}{
		{"an address that isn't token-aware", &pb.SweepTokensRequest{
			SweepToAddress: strangerAddress(t, false),
			Category:       category.String(),
			Kind:           pb.SweepTokensRequest_FUNGIBLE}},
		{"an invalid category", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: "ca7e",
			Kind: pb.SweepTokensRequest_FUNGIBLE}},
		{"a kind left out", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: category.String()}},
		{"a fungible sweep naming NFTs", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: category.String(),
			Kind: pb.SweepTokensRequest_FUNGIBLE,
			Nfts: []*pb.SweepTokensRequest_OutPoint{{
				TransactionHash: nft.TransactionHash,
				OutputIndex:     nft.OutputIndex}}}},
		{"a fungible sweep asking for all NFTs", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: category.String(),
			Kind: pb.SweepTokensRequest_FUNGIBLE, AllNfts: true}},
		{"an NFT's hash of the wrong length", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: category.String(),
			Kind: pb.SweepTokensRequest_NFTS,
			Nfts: []*pb.SweepTokensRequest_OutPoint{{
				TransactionHash: nft.TransactionHash[:31],
				OutputIndex:     nft.OutputIndex}}}},
		{"an NFT sweep naming none", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: category.String(),
			Kind: pb.SweepTokensRequest_NFTS}},
		{"an NFT sweep naming some and asking for all",
			&pb.SweepTokensRequest{
				SweepToAddress: to, Category: category.String(),
				Kind: pb.SweepTokensRequest_NFTS, AllNfts: true,
				Nfts: []*pb.SweepTokensRequest_OutPoint{{
					TransactionHash: nft.TransactionHash,
					OutputIndex:     nft.OutputIndex}}}},
		{"an unknown kind", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: category.String(), Kind: 7}},
		{"a category it doesn't hold", &pb.SweepTokensRequest{
			SweepToAddress: to, Category: chainhash.Hash{2}.String(),
			Kind: pb.SweepTokensRequest_FUNGIBLE}},
	}
	for _, test := range refused {
		_, err := s.SweepTokens(ctx, test.req)
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", test.name, err)
		}
	}
}

// grpcClient serves s over gRPC on a local port and returns a client of it, so
// that a test sees a call's trailer as a client does.
func grpcClient(t *testing.T, s *walletServer) pb.WalletServiceClient {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	pb.RegisterWalletServiceServer(server, s)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///"+listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewWalletServiceClient(conn)
}

// TestTooLargeTrailer checks that a send whose coins don't fit in one standard
// transaction fails with FailedPrecondition and too-large in its trailer, and
// that a send that fits has no such trailer.
func TestTooLargeTrailer(t *testing.T) {
	// 750 of the coins pay 7,500,000 satoshis, and about 675 inputs fit.
	var outs []*wire.TxOut
	for i := 0; i < 800; i++ {
		outs = append(outs, wire.NewTxOut(10000, nil, wire.TokenData{}))
	}
	s, _ := createdWallet(t, outs)
	client := grpcClient(t, s)
	to := strangerAddress(t, false)

	send := func(amount int64) (metadata.MD, error) {
		var md metadata.MD
		_, err := client.CreateTransaction(context.Background(),
			&pb.CreateTransactionRequest{
				Outputs: []*pb.CreateTransactionRequest_Output{{
					Address: to, Amount: amount}},
			}, grpc.Trailer(&md))
		return md, err
	}
	md, err := send(7500000)
	if status.Code(err) != codes.FailedPrecondition ||
		first(md, "too-large") != "true" {

		t.Errorf("a send too large: got %v, trailer %v; want "+
			"FailedPrecondition and too-large", err, md)
	}
	md, err = send(100000)
	if err != nil || first(md, "too-large") != "" {
		t.Errorf("a send that fits: got %v, trailer %v", err, md)
	}
}

// TestInsufficientFundsTrailer checks that a send the wallet holds too little
// BCH for fails with FailedPrecondition, telling the client, over gRPC, what it
// needs and has in its trailer, as the wallet works them out, and not that it's
// too large, for CreateTransaction and SweepTokens.
func TestInsufficientFundsTrailer(t *testing.T) {
	category := chainhash.Hash{0xca, 0x7e}
	// The token output's 1000 satoshis go to the output sending it, so the
	// fee comes from the plain coin, whose 100 are too few.
	s, _ := createdWallet(t, []*wire.TxOut{
		wire.NewTxOut(1000, nil, wire.TokenData{CategoryID: category,
			Amount: 40, BitField: wire.HAS_AMOUNT}),
		wire.NewTxOut(100, nil, wire.TokenData{}),
	})
	client := grpcClient(t, s)
	to := strangerAddress(t, true)

	w := s.wallet.Load()
	params := w.ChainParams()
	// check makes the call, and compares its trailer with the error the
	// wallet itself gives, the same send made directly.
	check := func(name string, call func(opt grpc.CallOption) error,
		direct error) {

		t.Helper()
		var funds txauthor.InsufficientFundsError
		if !errors.As(direct, &funds) {
			t.Fatalf("%s: the wallet gave %v, want insufficient funds",
				name, direct)
		}
		var md metadata.MD
		err := call(grpc.Trailer(&md))
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("%s: got %v, want FailedPrecondition", name, err)
		}
		need, err1 := strconv.ParseInt(first(md, "needed-satoshis"), 10, 64)
		have, err2 := strconv.ParseInt(first(md, "available-satoshis"), 10, 64)
		if err1 != nil || err2 != nil || have != 1100 ||
			need != int64(funds.Need) || need <= have ||
			first(md, "too-large") != "" {

			t.Errorf("%s: trailer %v; want 1100 available, %v needed, "+
				"and not too large", name, md, funds.Need)
		}
	}

	outputs := []*pb.CreateTransactionRequest_Output{{
		Address: to,
		Token: &pb.CreateTransactionRequest_TokenOutput{
			Category: category.String(), Amount: 40},
	}}
	txOuts, nfts, err := requestOutputs(outputs, params)
	if err != nil {
		t.Fatal(err)
	}
	_, direct := w.CreateUnsignedTx(0, txOuts, nfts, 0,
		txrules.DefaultRelayFeePerKb)
	check("CreateTransaction", func(opt grpc.CallOption) error {
		_, err := client.CreateTransaction(context.Background(),
			&pb.CreateTransactionRequest{Outputs: outputs}, opt)
		return err
	}, direct)

	addr, err := decodeAddress(to, params)
	if err != nil {
		t.Fatal(err)
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatal(err)
	}
	_, direct = w.SweepTokens(0, category, nil, false, script, 0,
		txrules.DefaultRelayFeePerKb)
	check("SweepTokens", func(opt grpc.CallOption) error {
		_, err := client.SweepTokens(context.Background(),
			&pb.SweepTokensRequest{SweepToAddress: to,
				Category: category.String(),
				Kind:     pb.SweepTokensRequest_FUNGIBLE}, opt)
		return err
	}, direct)
}

// first returns the first value of key in md, or "".
func first(md metadata.MD, key string) string {
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}

// TestSweepTokensUnmined checks that SweepTokens sends tokens that came in a
// transaction not yet mined, as it spends with no confirmations, so that
// tokens just received can be sent on.
func TestSweepTokensUnmined(t *testing.T) {
	category := chainhash.Hash{0xca, 0x7e}
	s, script := createdWallet(t, []*wire.TxOut{
		wire.NewTxOut(1000000, nil, wire.TokenData{}),
	})
	w := s.wallet.Load()
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{0x77}}, nil))
	tx.AddTxOut(wire.NewTxOut(1000, script, wire.TokenData{CategoryID: category,
		Amount: 30, BitField: wire.HAS_AMOUNT}))
	rec, err := wtxmgr.NewTxRecordFromMsgTx(tx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	err = walletdb.Update(w.Database(), func(dbtx walletdb.ReadWriteTx) error {
		ns := dbtx.ReadWriteBucket(txmgrNamespace)
		if err := w.TxStore.InsertTx(ns, rec, nil); err != nil {
			return err
		}
		return w.TxStore.AddCredit(ns, rec, nil, 0, false)
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := s.SweepTokens(context.Background(), &pb.SweepTokensRequest{
		SweepToAddress: strangerAddress(t, true),
		Category:       category.String(),
		Kind:           pb.SweepTokensRequest_FUNGIBLE,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.SentFungible != 30 || resp.LeftFungible != 0 {
		t.Errorf("sent %d, left %d; want the 30 not mined sent",
			resp.SentFungible, resp.LeftFungible)
	}
}
