package rpcserver

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gcash/bchd/chaincfg"
	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchutil"
	pb "github.com/gcash/bchwallet/rpc/walletrpc"
	"github.com/gcash/bchwallet/wallet"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// addressChain is a chain backend that watches the addresses the wallet gives
// it, as NextAddress needs.
type addressChain struct {
	fakeChain
}

func (c *addressChain) NotifyReceived([]bchutil.Address) error { return nil }

// TestTokenAwareAddresses checks that CurrentAddress and NextAddress return the
// token-aware form of an address on request, and that ValidateAddress tells the
// forms apart.
func TestTokenAwareAddresses(t *testing.T) {
	s := newNetworkTestServer(t, &addressChain{})
	ctx := context.Background()
	params := s.wallet.Load().ChainParams()

	plain, err := s.CurrentAddress(ctx, &pb.CurrentAddressRequest{})
	if err != nil {
		t.Fatal(err)
	}
	aware, err := s.CurrentAddress(ctx,
		&pb.CurrentAddressRequest{TokenAware: true})
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.NextAddress(ctx, &pb.NextAddressRequest{TokenAware: true})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		address    string
		tokenAware bool
	}{
		{plain.Address, false},
		{aware.Address, true},
		{next.Address, true},
	}
	var hashes [][]byte
	for _, test := range tests {
		addr, err := bchutil.DecodeAddress(test.address, params)
		if err != nil {
			t.Fatalf("%s: %v", test.address, err)
		}
		hashes = append(hashes, addr.ScriptAddress())
		ta, ok := addr.(bchutil.TokenAwareAddress)
		if !ok || ta.IsTokenAware() != test.tokenAware {
			t.Errorf("%s: token-aware %v, want %v", test.address,
				ok && ta.IsTokenAware(), test.tokenAware)
		}

		resp, err := s.ValidateAddress(ctx,
			&pb.ValidateAddressRequest{Address: test.address})
		if err != nil || !resp.Valid || resp.TokenAware != test.tokenAware {
			t.Errorf("ValidateAddress(%s): got %v, %v", test.address,
				resp, err)
		}
	}
	if !bytes.Equal(hashes[0], hashes[1]) {
		t.Error("the token-aware current address has another key")
	}

	resp, err := s.ValidateAddress(ctx,
		&pb.ValidateAddressRequest{Address: "not an address"})
	if err != nil || resp.Valid || resp.TokenAware {
		t.Errorf("ValidateAddress(not an address): got %v, %v", resp, err)
	}
}

// TestCurrentAddressLegacy checks that CurrentAddress gives the current address
// in its legacy form too, with the same key and network, whichever form was
// asked for.
func TestCurrentAddressLegacy(t *testing.T) {
	s := newNetworkTestServer(t, &addressChain{})
	ctx := context.Background()
	params := s.wallet.Load().ChainParams()

	for _, tokenAware := range []bool{false, true} {
		resp, err := s.CurrentAddress(ctx,
			&pb.CurrentAddressRequest{TokenAware: tokenAware})
		if err != nil {
			t.Fatal(err)
		}
		addr, err := bchutil.DecodeAddress(resp.Address, params)
		if err != nil {
			t.Fatalf("%s: %v", resp.Address, err)
		}
		legacy, err := bchutil.DecodeAddress(resp.LegacyAddress, params)
		if err != nil {
			t.Fatalf("token-aware %v: legacy address %q: %v", tokenAware,
				resp.LegacyAddress, err)
		}
		if _, ok := legacy.(*bchutil.LegacyAddressPubKeyHash); !ok {
			t.Errorf("token-aware %v: legacy address %s is a %T",
				tokenAware, resp.LegacyAddress, legacy)
		}
		if !legacy.IsForNet(params) {
			t.Errorf("token-aware %v: legacy address %s is for another network",
				tokenAware, resp.LegacyAddress)
		}
		if !strings.HasPrefix(resp.LegacyAddress, "1") {
			t.Errorf("token-aware %v: legacy address %s doesn't start with 1",
				tokenAware, resp.LegacyAddress)
		}
		if !bytes.Equal(legacy.ScriptAddress(), addr.ScriptAddress()) {
			t.Errorf("token-aware %v: legacy address %s has another key than %s",
				tokenAware, resp.LegacyAddress, resp.Address)
		}
	}
}

// TestLegacyAddressForms checks that legacyAddress writes a key address in the
// legacy form of the network given, and gives none for a script address.
func TestLegacyAddressForms(t *testing.T) {
	hash := bytes.Repeat([]byte{0x5a}, 20)
	params := &chaincfg.TestNet3Params
	key, err := bchutil.NewAddressPubKeyHash(hash, params)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := legacyAddress(key, params)
	if err != nil {
		t.Fatal(err)
	}
	want, err := bchutil.NewLegacyAddressPubKeyHash(hash, params)
	if err != nil {
		t.Fatal(err)
	}
	if legacy != want.EncodeAddress() {
		t.Errorf("legacy address %s, want %s", legacy, want.EncodeAddress())
	}
	if legacy[0] != 'm' && legacy[0] != 'n' {
		t.Errorf("testnet legacy address %s doesn't start with m or n", legacy)
	}

	script, err := bchutil.NewAddressScriptHashFromHash(hash, params)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err = legacyAddress(script, params)
	if err != nil || legacy != "" {
		t.Errorf("script address: legacy address %q, %v, want none", legacy, err)
	}
}

// TestValidateAddressForms checks that ValidateAddress says which addresses are
// legacy and which pay a script by its hash, in every form, so that a client
// can refuse a legacy script address, which may be a BTC one.
func TestValidateAddressForms(t *testing.T) {
	s := newNetworkTestServer(t, &addressChain{})
	ctx := context.Background()
	params := s.wallet.Load().ChainParams()
	hash := bytes.Repeat([]byte{0x5a}, 20)
	key, err := bchutil.NewAddressPubKeyHash(hash, params)
	if err != nil {
		t.Fatal(err)
	}
	script, err := bchutil.NewAddressScriptHashFromHash(hash, params)
	if err != nil {
		t.Fatal(err)
	}
	script32, err := bchutil.NewAddressScriptHash32FromHash(
		bytes.Repeat([]byte{0x5a}, 32), params)
	if err != nil {
		t.Fatal(err)
	}
	legacyKey, err := bchutil.NewLegacyAddressPubKeyHash(hash, params)
	if err != nil {
		t.Fatal(err)
	}
	legacyScript, err := bchutil.NewLegacyAddressScriptHashFromHash(hash,
		params)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name               string
		address            string
		tokenAware, legacy bool
		scriptHash         bool
	}{
		{"CashAddr key", key.EncodeCashAddress(false), false, false, false},
		{"token-aware key", key.EncodeCashAddress(true), true, false, false},
		{"CashAddr script", script.EncodeCashAddress(false), false, false,
			true},
		{"token-aware script", script.EncodeCashAddress(true), true, false,
			true},
		{"32-byte script", script32.EncodeCashAddress(false), false, false,
			true},
		{"legacy key", legacyKey.EncodeAddress(), false, true, false},
		{"legacy script", legacyScript.EncodeAddress(), false, true, true},
	}
	for _, test := range tests {
		resp, err := s.ValidateAddress(ctx,
			&pb.ValidateAddressRequest{Address: test.address})
		if err != nil || !resp.Valid || resp.TokenAware != test.tokenAware ||
			resp.Legacy != test.legacy || resp.ScriptHash != test.scriptHash {

			t.Errorf("%s %s: got %v, %v; want token-aware %v, legacy "+
				"%v, script hash %v", test.name, test.address, resp, err,
				test.tokenAware, test.legacy, test.scriptHash)
		}
	}

	// A legacy address of another network isn't valid, nor said legacy.
	otherKey, err := bchutil.NewLegacyAddressPubKeyHash(hash,
		&chaincfg.TestNet3Params)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.ValidateAddress(ctx,
		&pb.ValidateAddressRequest{Address: otherKey.EncodeAddress()})
	if err != nil || resp.Valid || resp.Legacy {
		t.Errorf("a testnet legacy address: got %v, %v", resp, err)
	}
}

// TestMarshalTokens checks that tokens are marshaled with their category in the
// byte order of transaction IDs, as explorers show it, and that an output
// without tokens leaves the field unset.
func TestMarshalTokens(t *testing.T) {
	category := [32]byte{0: 0xaa, 31: 0x01}
	want := "01" + strings.Repeat("00", 30) + "aa"
	token := wire.TokenData{
		CategoryID: category,
		Amount:     5,
		Commitment: []byte{7},
		BitField: wire.HAS_AMOUNT | wire.HAS_NFT |
			wire.HAS_COMMITMENT_LENGTH | wire.MINTING,
	}

	outputs := marshalTransactionOutputs([]wallet.TransactionSummaryOutput{
		{Index: 0, Token: token},
		{Index: 1},
	})
	got := outputs[0].Token
	if got == nil || got.Category != want || got.Amount != 5 || !got.HasNft ||
		got.Capability != pb.TokenData_MINTING ||
		!bytes.Equal(got.Commitment, []byte{7}) {

		t.Errorf("output token: got %v, want category %s", got, want)
	}
	if outputs[1].Token != nil {
		t.Errorf("output without tokens: got %v", outputs[1].Token)
	}

	inputs := marshalTransactionInputs([]wallet.TransactionSummaryInput{
		{PreviousToken: token},
	})
	if inputs[0].PreviousToken == nil ||
		inputs[0].PreviousToken.Category != want {

		t.Errorf("input token: got %v", inputs[0].PreviousToken)
	}

	op := wire.OutPoint{Hash: chainhash.Hash{3}, Index: 2}
	bals := marshalTokenBalances([]wallet.TokenBalance{{
		Category: category,
		Amount:   5,
		NFTs: []wallet.TokenNFT{{
			OutPoint:   op,
			Capability: wire.MUTABLE,
			Commitment: []byte{7},
		}},
		Outputs: []wallet.TokenOutput{{
			OutPoint: op,
			Amount:   1500,
			Token:    token,
		}},
	}})
	if len(bals) != 1 || bals[0].Category != want || bals[0].Amount != 5 ||
		len(bals[0].Nfts) != 1 || len(bals[0].Outputs) != 1 {

		t.Fatalf("balances: got %v", bals)
	}
	out := bals[0].Outputs[0]
	if !bytes.Equal(out.TransactionHash, op.Hash[:]) || out.OutputIndex != 2 ||
		out.Satoshis != 1500 || out.Token == nil ||
		out.Token.Category != want || out.Token.Amount != 5 ||
		!out.Token.HasNft || out.Token.Capability != pb.TokenData_MINTING ||
		!bytes.Equal(out.Token.Commitment, []byte{7}) {

		t.Errorf("output: got %v", out)
	}
	nft := bals[0].Nfts[0]
	if !bytes.Equal(nft.TransactionHash, op.Hash[:]) || nft.OutputIndex != 2 ||
		nft.Capability != pb.TokenData_MUTABLE ||
		!bytes.Equal(nft.Commitment, []byte{7}) {

		t.Errorf("NFT: got %v", nft)
	}
}

// TestRequestTokenOutputs checks that requestOutputs reads the tokens an output
// sends, and refuses malformed tokens and tokens to an address that isn't
// token-aware.
func TestRequestTokenOutputs(t *testing.T) {
	a := newTestAddresses(t)
	category := "01" + strings.Repeat("00", 30) + "aa"
	nftHash := chainhash.Hash{3}
	token := func(category string, amount uint64) *pb.CreateTransactionRequest_TokenOutput {
		return &pb.CreateTransactionRequest_TokenOutput{
			Category: category,
			Amount:   amount,
		}
	}

	outputs, nfts, err := requestOutputs([]*pb.CreateTransactionRequest_Output{
		{Address: a.tokenAware, Token: token(category, 5)},
		{Address: a.tokenAware, Amount: 1000,
			Token: &pb.CreateTransactionRequest_TokenOutput{
				Category:           category,
				NftTransactionHash: nftHash[:],
				NftOutputIndex:     2,
			}},
	}, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	want := [32]byte{0: 0xaa, 31: 0x01}
	if len(outputs) != 2 || outputs[0].Value != 0 ||
		outputs[0].TokenData.CategoryID != want ||
		outputs[0].TokenData.Amount != 5 ||
		outputs[0].TokenData.BitField != wire.HAS_AMOUNT || nfts[0] != nil {

		t.Errorf("fungible output: got %+v, NFT %v", outputs[0], nfts[0])
	}
	if outputs[1].Value != 1000 || outputs[1].TokenData.CategoryID != want ||
		!outputs[1].TokenData.IsEmpty() || nfts[1] == nil ||
		*nfts[1] != (wire.OutPoint{Hash: nftHash, Index: 2}) {

		t.Errorf("NFT output: got %+v, NFT %v", outputs[1], nfts[1])
	}

	invalid := []struct {
		name string
		out  *pb.CreateTransactionRequest_Output
	}{
		{"address that isn't token-aware",
			&pb.CreateTransactionRequest_Output{Address: a.cashAddr,
				Token: token(category, 5)}},
		{"legacy address",
			&pb.CreateTransactionRequest_Output{Address: a.legacy,
				Token: token(category, 5)}},
		{"short category",
			&pb.CreateTransactionRequest_Output{Address: a.tokenAware,
				Token: token("abcd", 5)}},
		{"category that isn't hex",
			&pb.CreateTransactionRequest_Output{Address: a.tokenAware,
				Token: token(strings.Repeat("zz", 32), 5)}},
		{"neither an amount nor an NFT",
			&pb.CreateTransactionRequest_Output{Address: a.tokenAware,
				Token: token(category, 0)}},
		{"more tokens than can exist",
			&pb.CreateTransactionRequest_Output{Address: a.tokenAware,
				Token: token(category, wire.MAX_FT_AMOUNT+1)}},
		{"short NFT hash",
			&pb.CreateTransactionRequest_Output{Address: a.tokenAware,
				Token: &pb.CreateTransactionRequest_TokenOutput{
					Category:           category,
					NftTransactionHash: nftHash[:31],
				}}},
		{"negative amount",
			&pb.CreateTransactionRequest_Output{Address: a.tokenAware,
				Amount: -1, Token: token(category, 5)}},
	}
	for _, test := range invalid {
		_, _, err := requestOutputs(
			[]*pb.CreateTransactionRequest_Output{test.out},
			&chaincfg.MainNetParams)
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", test.name, err)
		}
	}
}

// TestTokenErrorCodes checks the gRPC codes of the wallet's errors with
// tokens: a send it refuses is an invalid argument, and a burn it won't sign
// a failed precondition.
func TestTokenErrorCodes(t *testing.T) {
	send := fmt.Errorf("%w: too few tokens", wallet.ErrTokenSend)
	if code := errorCode(send); code != codes.InvalidArgument {
		t.Errorf("token send: got %v, want InvalidArgument", code)
	}
	burn := fmt.Errorf("%w of category 00", wallet.ErrTokenBurn)
	if code := errorCode(burn); code != codes.FailedPrecondition {
		t.Errorf("token burn: got %v, want FailedPrecondition", code)
	}
}
