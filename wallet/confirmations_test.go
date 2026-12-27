package wallet

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchwallet/waddrmgr"
	"github.com/gcash/bchwallet/wallet/txrules"
	"github.com/gcash/bchwallet/wtxmgr"
)

// TestConfirmationsFromTip checks that the wallet counts confirmations, and
// the maturity of coinbase outputs, to the chain's tip rather than to the
// block it is synced to, which a rescan moves back, so that while a rescan
// runs the outputs mined above that block are in the balance and can be spent.
func TestConfirmationsFromTip(t *testing.T) {
	// The chain's tip is at height 200, and the wallet is synced to block
	// 10, as during a rescan from block 10.
	w := newRescanningWallet(t)
	script := walletScript(t, w)
	insertTx(t, w, &wire.MsgTx{
		Version: wire.TxVersion,
		TxIn:    []*wire.TxIn{{}},
		TxOut:   []*wire.TxOut{wire.NewTxOut(100000, script, wire.TokenData{})},
	}, &wtxmgr.BlockMeta{
		Block: wtxmgr.Block{Hash: chainhash.Hash{150}, Height: 150},
		Time:  time.Unix(1700000000, 0),
	}, 0)

	// A coinbase output mined at height 50 has the 100 confirmations it
	// needs at the tip.
	addCoinbase(t, w, script, 70000, 50)

	bals, err := w.CalculateAccountBalances(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if bals.Spendable != 170000 || bals.ImmatureReward != 0 {
		t.Errorf("spendable %v and immature %v, want 170000 and 0 "+
			"satoshis", int64(bals.Spendable),
			int64(bals.ImmatureReward))
	}

	outputs, err := w.UnspentOutputs(OutputSelectionPolicy{
		Account:               0,
		RequiredConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(outputs) != 2 {
		t.Errorf("UnspentOutputs returned %d outputs, want 2",
			len(outputs))
	}

	_, err = w.CreateUnsignedTx(0, []*wire.TxOut{
		wire.NewTxOut(150000, script, wire.TokenData{}),
	}, nil, 1, txrules.DefaultRelayFeePerKb)
	if err != nil {
		t.Errorf("CreateUnsignedTx: %v", err)
	}
}

// tickChainClient is a chain backend with a block a minute, whose 1-minute blocks
// activated at the block at height activation, or that can't tell when they did.
type tickChainClient struct {
	mockChainClient
	height, activation int32
	err                error
}

const tickActivationTime = 1810382400

func (c *tickChainClient) GetBestBlock() (*chainhash.Hash, int32, error) {
	hash := tickHash(c.height)
	return &hash, c.height, nil
}

func (c *tickChainClient) GetBlockHash(height int64) (*chainhash.Hash, error) {
	hash := tickHash(int32(height))
	return &hash, c.err
}

func (c *tickChainClient) GetBlockHeader(hash *chainhash.Hash) (*wire.BlockHeader, error) {
	height := int32(binary.LittleEndian.Uint32(hash[:]))
	// A block's median time past is the time of the one 5 blocks before it.
	since := time.Duration(height-(c.activation-5)) * time.Minute
	return &wire.BlockHeader{
		PrevBlock: tickHash(height - 1),
		Timestamp: time.Unix(tickActivationTime, 0).Add(since),
	}, nil
}

// tickHash returns the hash of tickChainClient's block at height.
func tickHash(height int32) chainhash.Hash {
	var hash chainhash.Hash
	binary.LittleEndian.PutUint32(hash[:], uint32(height))
	hash[31] = 1
	return hash
}

// TestCoinbaseMaturity1MinuteBlocks checks that the wallet doesn't offer or spend a
// coinbase output until it has matured by the 1-minute blocks of the 2027 upgrade,
// which takes more than 100 confirmations, and that it takes every block for one
// while the chain backend can't tell when they activated.
func TestCoinbaseMaturity1MinuteBlocks(t *testing.T) {
	w := newRegtestWallet(t)
	params := *w.chainParams
	params.Upgrade2027ActivationTime = tickActivationTime
	w.chainParams = &params
	script := walletScript(t, w)

	// 40 blocks of 10 minutes and 600 of 1 minute make up the 100 blocks of 10
	// minutes that it needs in the block that spends it.
	const mined, activation = 100, 140
	addCoinbase(t, w, script, 70000, mined)

	for _, test := range []struct {
		name   string
		tip    int32
		err    error
		mature bool
	}{
		{"100 confirmations", mined + 99, nil, false},
		{"a block early", activation + 600 - 2, nil, false},
		{"matured", activation + 600 - 1, nil, true},
		{"matured, no answer", activation + 600 - 1, errors.New("no answer"), false},
		{"a block early, no answer", mined + 1000 - 2, errors.New("no answer"), false},
		{"1000 blocks, no answer", mined + 1000 - 1, errors.New("no answer"), true},
	} {
		w.chainClient = &tickChainClient{height: test.tip, activation: activation, err: test.err}

		bals, err := w.CalculateAccountBalances(0, 1)
		if err != nil {
			t.Fatal(err)
		}
		if mature := bals.Spendable == 70000 && bals.ImmatureReward == 0; mature != test.mature {
			t.Errorf("%s: spendable %d, immature %d", test.name,
				int64(bals.Spendable), int64(bals.ImmatureReward))
		}
		balance, err := w.CalculateBalance(1)
		if err != nil {
			t.Fatal(err)
		}
		accounts, err := w.AccountBalances(waddrmgr.KeyScopeBIP0044, 1)
		if err != nil {
			t.Fatal(err)
		}
		if (balance == 70000) != test.mature || accounts[0].AccountBalance != balance {
			t.Errorf("%s: balance %d, of the account %d", test.name,
				int64(balance), int64(accounts[0].AccountBalance))
		}
		outputs, err := w.UnspentOutputs(OutputSelectionPolicy{RequiredConfirmations: 1})
		if err != nil {
			t.Fatal(err)
		}
		unspent, err := w.ListUnspent(1, math.MaxInt32, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (len(outputs) == 1) != test.mature || len(unspent) != len(outputs) {
			t.Errorf("%s: %d unspent outputs, %d listed", test.name,
				len(outputs), len(unspent))
		}
		_, err = w.CreateUnsignedTx(0, []*wire.TxOut{
			wire.NewTxOut(50000, script, wire.TokenData{}),
		}, nil, 1, txrules.DefaultRelayFeePerKb)
		if (err == nil) != test.mature {
			t.Errorf("%s: CreateUnsignedTx: %v", test.name, err)
		}
		txs, err := w.ListAllTransactions()
		if err != nil {
			t.Fatal(err)
		}
		category := CreditImmature
		if test.mature {
			category = CreditGenerate
		}
		if len(txs) != 1 || txs[0].Category != category.String() ||
			txs[0].Confirmations != int64(test.tip-mined+1) {
			t.Errorf("%s: listed %+v", test.name, txs)
		}
	}
}
