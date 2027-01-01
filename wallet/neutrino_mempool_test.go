// Copyright (c) 2027 The bchwallet developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wallet

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gcash/bchd/chaincfg"
	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/integration/rpctest"
	"github.com/gcash/bchd/txscript"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchutil"
	"github.com/gcash/bchutil/hdkeychain"
	"github.com/gcash/bchwallet/chain"
	"github.com/gcash/bchwallet/waddrmgr"
	"github.com/gcash/bchwallet/walletdb"
	"github.com/gcash/neutrino"
)

// messageCounter passes the connections it accepts on to a node, and counts the
// messages sent to the node by their command.
type messageCounter struct {
	net.Listener
	mu     sync.Mutex
	counts map[string]int
}

// newMessageCounter returns a messageCounter for the node at addr.
func newMessageCounter(t *testing.T, addr string) *messageCounter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	c := &messageCounter{Listener: ln, counts: make(map[string]int)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			node, err := net.Dial("tcp", addr)
			if err != nil {
				_ = conn.Close()
				continue
			}
			go func() {
				_, _ = io.Copy(conn, node)
				_ = conn.Close()
			}()
			go func() {
				c.pass(node, conn)
				_ = node.Close()
			}()
		}
	}()
	return c
}

// pass copies messages from a connection to the node until either ends.
func (c *messageCounter) pass(node io.Writer, conn io.Reader) {
	var header [wire.MessageHeaderSize]byte
	for {
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return
		}
		command := string(bytes.TrimRight(header[4:4+wire.CommandSize], "\x00"))
		c.mu.Lock()
		c.counts[command]++
		c.mu.Unlock()
		if _, err := node.Write(header[:]); err != nil {
			return
		}
		size := int64(binary.LittleEndian.Uint32(header[4+wire.CommandSize:]))
		if _, err := io.CopyN(node, conn, size); err != nil {
			return
		}
	}
}

// count returns how many messages with command were sent to the node.
func (c *messageCounter) count(command string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[command]
}

// activeAddresses returns the addresses the wallet has derived.
func activeAddresses(t *testing.T, w *Wallet) map[string]bchutil.Address {
	t.Helper()
	addrs := make(map[string]bchutil.Address)
	err := walletdb.View(w.db, func(dbtx walletdb.ReadTx) error {
		ns := dbtx.ReadBucket(waddrmgrNamespaceKey)
		return w.Manager.ForEachActiveAddress(ns, func(addr bchutil.Address) error {
			addrs[addr.EncodeAddress()] = addr
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return addrs
}

// waitUntil waits for done to return true.
func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !done(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestNewAddressesAskForNoMempool checks, against a node, that a wallet on script
// filters asks for no mempool when an unconfirmed payment has it derive and
// watch new addresses.  Asking right after the interval with the payment came
// would tell the node which transaction was the wallet's.  A payment to one of
// the new addresses is heard of all the same, from the interval that holds it.
func TestNewAddressesAskForNoMempool(t *testing.T) {
	node, err := rpctest.New(&chaincfg.SimNetParams, nil, []string{"--txindex"})
	if err != nil {
		t.Fatalf("unable to create harness: %v", err)
	}
	defer func() { _ = node.TearDown() }()
	if err := node.SetUp(true, 10); err != nil {
		t.Fatalf("unable to set up harness: %v", err)
	}
	counter := newMessageCounter(t, node.P2PAddress())

	dataDir := t.TempDir()
	db, err := walletdb.Create("bdb", filepath.Join(dataDir, "neutrino.db"), true)
	if err != nil {
		t.Fatalf("unable to create db: %v", err)
	}
	defer func() { _ = db.Close() }()
	svc, err := neutrino.NewChainService(neutrino.Config{
		DataDir:      dataDir,
		Database:     db,
		ChainParams:  chaincfg.SimNetParams,
		ConnectPeers: []string{counter.Addr().String()},
		FilterType:   wire.GCSFilterScripts,
	})
	if err != nil {
		t.Fatalf("unable to create ChainService: %v", err)
	}
	defer func() { _ = svc.Stop() }()

	seed, err := hdkeychain.GenerateSeed(hdkeychain.MinSeedBytes)
	if err != nil {
		t.Fatal(err)
	}
	loader := NewLoader(&chaincfg.SimNetParams, t.TempDir(), true, 250)
	w, err := loader.CreateNewWallet([]byte("hello"), []byte("world"), seed, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loader.UnloadWallet() }()
	client := chain.NewNeutrinoClient(&chaincfg.SimNetParams, svc)
	if err := client.Start(); err != nil {
		t.Fatalf("unable to start the client: %v", err)
	}
	w.SynchronizeRPC(client)

	pay := func(addr bchutil.Address) chainhash.Hash {
		t.Helper()
		script, err := txscript.PayToAddrScript(addr)
		if err != nil {
			t.Fatal(err)
		}
		payment, err := node.CreateTransaction(
			[]*wire.TxOut{{Value: 1000000, PkScript: script}}, 10, true,
		)
		if err != nil {
			t.Fatalf("unable to create payment: %v", err)
		}
		if _, err := node.Node.SendRawTransaction(payment, true); err != nil {
			t.Fatalf("unable to send payment: %v", err)
		}
		return payment.TxHash()
	}
	hears := func(hash chainhash.Hash) func() bool {
		return func() bool {
			var unmined []*chainhash.Hash
			err := walletdb.View(w.db, func(dbtx walletdb.ReadTx) error {
				var err error
				ns := dbtx.ReadBucket(wtxmgrNamespaceKey)
				unmined, err = w.TxStore.UnminedTxHashes(ns)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range unmined {
				if *h == hash {
					return true
				}
			}
			return false
		}
	}

	// A payment to someone else has the node send the filter of an interval.
	// The wallet then has it announce no transactions, with a fee filter, so
	// that the payments below can only come from intervals.
	waitUntil(t, "the wallet to sync", w.ChainSynced)
	someone, err := bchutil.NewAddressPubKeyHash(make([]byte, 20), &chaincfg.SimNetParams)
	if err != nil {
		t.Fatal(err)
	}
	pay(someone)
	waitUntil(t, "the end of announcements", func() bool {
		return counter.count(wire.CmdFeeFilter) > 0
	})

	// The wallet asks for the mempool when it starts, to find what was sent
	// while it was stopped.  The requests of the start are over once none
	// came for three ticks of the one that sends them.
	filters, since := 0, time.Now()
	waitUntil(t, "the requests of the start", func() bool {
		if n := counter.count(wire.CmdGetCFMempool); n != filters {
			filters, since = n, time.Now()
		}
		return filters > 0 && time.Since(since) > 3*time.Second
	})
	mempools, intervals := counter.count(wire.CmdMemPool), counter.count(wire.CmdGetMpTxs)

	addr, err := w.CurrentAddress(0, waddrmgr.KeyScopeBIP0044)
	if err != nil {
		t.Fatal(err)
	}
	before := activeAddresses(t, w)
	waitUntil(t, "the first payment", hears(pay(addr)))
	var derived bchutil.Address
	waitUntil(t, "the addresses derived for it", func() bool {
		for name, addr := range activeAddresses(t, w) {
			if before[name] == nil {
				derived = addr
				return true
			}
		}
		return false
	})
	waitUntil(t, "the payment to a derived address", hears(pay(derived)))

	if n := counter.count(wire.CmdGetCFMempool); n != filters {
		t.Errorf("asked for the filter of the mempool %d times after a payment",
			n-filters)
	}
	if n := counter.count(wire.CmdMemPool); n != mempools {
		t.Errorf("asked for the mempool %d times after a payment", n-mempools)
	}
	if n := counter.count(wire.CmdGetMpTxs); n < intervals+2 {
		t.Errorf("asked for intervals %d times, want once for each payment",
			n-intervals)
	}
}
