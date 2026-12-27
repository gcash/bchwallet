// Copyright (c) 2013-2015 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package wallet

import (
	"bytes"
	"fmt"
	"time"

	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/txscript"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchutil"
	"github.com/gcash/bchwallet/chain"
	"github.com/gcash/bchwallet/waddrmgr"
	"github.com/gcash/bchwallet/walletdb"
	"github.com/gcash/bchwallet/wtxmgr"
)

const (
	// birthdayBlockDelta is the maximum time delta allowed between our
	// birthday timestamp and our birthday block's timestamp when searching
	// for a better birthday block candidate (if possible).
	birthdayBlockDelta = 2 * time.Hour
)

func (w *Wallet) handleChainNotifications() {
	defer w.wg.Done()

	chainClient, err := w.requireChainClient()
	if err != nil {
		log.Errorf("handleChainNotifications called without RPC client")
		return
	}

	catchUpHashes := func(w *Wallet, client chain.Interface,
		height int32) error {
		// TODO(aakselrod): There's a race conditon here, which
		// happens when a reorg occurs between the
		// rescanProgress notification and the last GetBlockHash
		// call. The solution when using bchd is to make bchd
		// send blockconnected notifications with each block
		// the way Neutrino does, and get rid of the loop. The
		// other alternative is to check the final hash and,
		// if it doesn't match the original hash returned by
		// the notification, to roll back and restart the
		// rescan.
		log.Infof("Catching up block hashes to height %d, this"+
			" might take a while", height)
		err := walletdb.Update(w.db, func(tx walletdb.ReadWriteTx) error {
			ns := tx.ReadWriteBucket(waddrmgrNamespaceKey)

			startBlock := w.Manager.SyncedTo()

			for i := startBlock.Height + 1; i <= height; i++ {
				hash, err := client.GetBlockHash(int64(i))
				if err != nil {
					return err
				}
				header, err := chainClient.GetBlockHeader(hash)
				if err != nil {
					return err
				}

				bs := waddrmgr.BlockStamp{
					Height:    i,
					Hash:      *hash,
					Timestamp: header.Timestamp,
				}
				err = w.Manager.SetSyncedTo(ns, &bs)
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			log.Errorf("Failed to update address manager "+
				"sync state for height %d: %v", height, err)
		}

		log.Info("Done catching up block hashes")
		return err
	}

	for {
		select {
		case n, ok := <-chainClient.Notifications():
			if !ok {
				return
			}

			var notificationName string
			var err error
			switch n := n.(type) {
			case chain.ClientConnected:
				// Before attempting to sync with our backend,
				// we'll make sure that our birthday block has
				// been set correctly to potentially prevent
				// missing relevant events.
				birthdayStore := &walletBirthdayStore{
					db:      w.db,
					manager: w.Manager,
				}
				birthdayBlock, err := birthdaySanityCheck(
					chainClient, birthdayStore,
				)
				if err != nil && !waddrmgr.IsError(err, waddrmgr.ErrBirthdayBlockNotSet) {
					w.fatal(fmt.Errorf("unable to sanity "+
						"check wallet birthday block: %v",
						err))
					return
				}

				err = w.syncWithChain(birthdayBlock)
				if err != nil && !w.ShuttingDown() {
					w.fatal(fmt.Errorf("unable to synchronize "+
						"wallet to chain: %v", err))
					return
				}
			case chain.BlockConnected:
				err = walletdb.Update(w.db, func(tx walletdb.ReadWriteTx) error {
					return w.connectBlock(tx, wtxmgr.BlockMeta(n))
				})
				notificationName = "block connected"
			case chain.BlockDisconnected:
				err = walletdb.Update(w.db, func(tx walletdb.ReadWriteTx) error {
					return w.disconnectBlock(tx, wtxmgr.BlockMeta(n))
				})
				notificationName = "block disconnected"
			case chain.RelevantTx:
				if !w.interruptRecovery() {
					return
				}
				err = walletdb.Update(w.db, func(tx walletdb.ReadWriteTx) error {
					return w.addNotifiedTx(tx, n.TxRecord, n.Block)
				})
				if err == nil {
					w.watchNewAddrs(chainClient)
				}
				notificationName = "relevant transaction"
			case chain.FilteredBlockConnected:
				// Atomically update for the whole block.  The RPC
				// client hands over a block's relevant transactions
				// this way too, so a recovery's filter request is
				// interrupted as for a relevant transaction.
				if len(n.RelevantTxs) > 0 {
					if !w.interruptRecovery() {
						return
					}
					err = walletdb.Update(w.db, func(
						tx walletdb.ReadWriteTx) error {
						return w.addBlockTxs(tx,
							n.RelevantTxs, n.Block)
					})
					if err == nil {
						w.watchNewAddrs(chainClient)
					}
				}
				notificationName = "filtered block connected"

			case chain.FilterHeadersRolledBack:
				err = w.resyncAfterFilterRollback(chainClient,
					n.Height)
				notificationName = "filter header rollback"

			// The following require some database maintenance, but also
			// need to be reported to the wallet's rescan goroutine.
			case *chain.RescanProgress:
				err = catchUpHashes(w, chainClient, n.Height)
				notificationName = "rescan progress"
				select {
				case w.rescanNotifications <- n:
				case <-w.quitChan():
					return
				}
			case *chain.RescanFinished:
				err = catchUpHashes(w, chainClient, n.Height)
				notificationName = "rescan finished"
				w.SetChainSynced(true)
				select {
				case w.rescanNotifications <- n:
				case <-w.quitChan():
					return
				}
			}
			if err != nil {
				// If we received a block connected notification
				// while rescanning, then we can ignore logging
				// the error as we'll properly catch up once we
				// process the RescanFinished notification.
				if notificationName == "block connected" &&
					waddrmgr.IsError(err, waddrmgr.ErrBlockNotFound) &&
					!w.ChainSynced() {

					log.Debugf("Received block connected "+
						"notification for height %v "+
						"while rescanning",
						n.(chain.BlockConnected).Height)
					continue
				}

				log.Errorf("Unable to process chain backend "+
					"%v notification: %v", notificationName,
					err)
			}
		case <-w.quit:
			return
		}
	}
}

// resyncAfterFilterRollback scans the blocks above height again, once the SPV
// client found its filter headers wrong above height and rolled them back.  The
// wallet scanned those blocks with filters checked against them, which may have
// left out its transactions and the addresses it used.  The rescan finds the
// transactions to the addresses the wallet knows again, as it rewinds itself,
// but it watches only the unused addresses the wallet keeps past the last used,
// where the scan for used addresses looks a recovery window ahead.  So the
// wallet moves the block it is synced to back to height, and once the client
// has synced its filter headers again, runs the scan for used addresses from
// there, as at a start, and restarts the rescan from where the scan ends, with
// all it watches.  The scan saves its progress, so a wallet that stops part way
// resumes it at its next start.  It restarts the rescan directly rather than
// through a rescan job, as the rescan it replaces may be one whose job hasn't
// finished, which the new rescan's end then finishes.
func (w *Wallet) resyncAfterFilterRollback(chainClient chain.Interface,
	height int32) error {

	syncedTo := w.Manager.SyncedTo()
	if height >= syncedTo.Height || w.recoveryWindow == 0 {
		return nil
	}

	// Moving the synced block back needs the hash of the block before the
	// one it moves to, which the wallet keeps for the last MaxReorgDepth
	// blocks it synced, and from the block its first sync started at, so
	// it moves back to the lowest such block at or above height.
	target := height
	var hash *chainhash.Hash
	err := walletdb.View(w.db, func(tx walletdb.ReadTx) error {
		ns := tx.ReadBucket(waddrmgrNamespaceKey)
		for ; target < syncedTo.Height; target++ {
			if _, err := w.Manager.BlockHash(ns, target-1); err != nil {
				continue
			}
			var err error
			hash, err = w.Manager.BlockHash(ns, target)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if hash == nil {
		log.Warnf("The filter headers were rolled back to block %d, "+
			"below the blocks the wallet keeps, so it can't scan "+
			"them again", height)
		return nil
	}
	if target > height {
		log.Warnf("The filter headers were rolled back to block %d, "+
			"below the blocks the wallet keeps, so it scans the "+
			"blocks after %d again", height, target)
	} else {
		log.Infof("The filter headers were rolled back to block %d, so "+
			"the wallet scans the blocks after it again", height)
	}

	header, err := chainClient.GetBlockHeader(hash)
	if err != nil {
		return err
	}
	var birthday waddrmgr.BlockStamp
	err = walletdb.Update(w.db, func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(waddrmgrNamespaceKey)
		err := w.Manager.SetSyncedTo(ns, &waddrmgr.BlockStamp{
			Height:    target,
			Hash:      *hash,
			Timestamp: header.Timestamp,
		})
		if err != nil {
			return err
		}
		birthday, _, err = w.Manager.BirthdayBlock(ns)
		return err
	})
	if err != nil {
		return err
	}

	if err := w.waitUntilBackendSynced(chainClient); err != nil {
		return err
	}
	if err := w.recovery(chainClient, &birthday); err != nil {
		return err
	}

	w.newAddrsMu.Lock()
	w.newAddrs = nil
	w.newAddrsMu.Unlock()
	var (
		addrs   []bchutil.Address
		unspent []wtxmgr.Credit
	)
	err = walletdb.View(w.db, func(dbtx walletdb.ReadTx) error {
		addrs, unspent, err = w.activeData(dbtx)
		return err
	})
	if err != nil {
		return err
	}
	outpoints, err := w.watchedOutPoints(unspent)
	if err != nil {
		return err
	}
	syncedTo = w.Manager.SyncedTo()
	return chainClient.Rescan(&syncedTo.Hash, addrs, outpoints)
}

// connectBlock handles a chain server notification by marking a wallet
// that's currently in-sync with the chain server as being synced up to
// the passed block.
func (w *Wallet) connectBlock(dbtx walletdb.ReadWriteTx, b wtxmgr.BlockMeta) error {
	addrmgrNs := dbtx.ReadWriteBucket(waddrmgrNamespaceKey)

	bs := waddrmgr.BlockStamp{
		Height:    b.Height,
		Hash:      b.Hash,
		Timestamp: b.Time,
	}
	err := w.Manager.SetSyncedTo(addrmgrNs, &bs)
	if err != nil {
		return err
	}

	// Notify interested clients of the connected block.
	//
	// TODO: move all notifications outside of the database transaction.
	w.NtfnServer.notifyAttachedBlock(dbtx, &b)
	return nil
}

// disconnectBlock handles a chain server reorganize by rolling back all
// block history from the reorged block for a wallet in-sync with the chain
// server.
func (w *Wallet) disconnectBlock(dbtx walletdb.ReadWriteTx, b wtxmgr.BlockMeta) error {
	addrmgrNs := dbtx.ReadWriteBucket(waddrmgrNamespaceKey)
	txmgrNs := dbtx.ReadWriteBucket(wtxmgrNamespaceKey)

	if !w.ChainSynced() {
		return nil
	}

	// Disconnect the removed block and all blocks after it if we know about
	// the disconnected block. Otherwise, the block is in the future.
	if b.Height <= w.Manager.SyncedTo().Height {
		hash, err := w.Manager.BlockHash(addrmgrNs, b.Height)
		if err != nil {
			return err
		}
		if bytes.Equal(hash[:], b.Hash[:]) {
			bs := waddrmgr.BlockStamp{
				Height: b.Height - 1,
			}
			hash, err = w.Manager.BlockHash(addrmgrNs, bs.Height)
			if err != nil {
				return err
			}
			bs.Hash = *hash

			client := w.ChainClient()
			header, err := client.GetBlockHeader(hash)
			if err != nil {
				return err
			}

			bs.Timestamp = header.Timestamp
			err = w.Manager.SetSyncedTo(addrmgrNs, &bs)
			if err != nil {
				return err
			}

			err = w.TxStore.Rollback(txmgrNs, b.Height)
			if err != nil {
				return err
			}
		}
	}

	// Notify interested clients of the disconnected block.
	w.NtfnServer.notifyDetachedBlock(&b.Hash)

	return nil
}

// addBlockTxs records those of a block's transactions that the chain backend
// reports that are the wallet's, each after the ones among them whose outputs
// it spends. The transaction store marks a credit spent only when it records
// the spending transaction after the credit, and since the canonical
// transaction ordering upgrade, blocks order their transactions by txid,
// which can list a transaction before its parent.
func (w *Wallet) addBlockTxs(dbtx walletdb.ReadWriteTx,
	recs []*wtxmgr.TxRecord, block *wtxmgr.BlockMeta) error {

	for _, rec := range sortParentsFirst(recs) {
		if err := w.addNotifiedTx(dbtx, rec, block); err != nil {
			return err
		}
	}
	return nil
}

// addNotifiedTx records a transaction that the chain backend reports if it is
// the wallet's. A backend reports every transaction that pays an address or
// spends an output it watches, which can be more than the wallet's: once the
// wallet publishes a transaction that spends none of its outputs, the backend
// also watches the addresses it pays and the outputs it pays them, so it
// reports their owners' later transactions too.
func (w *Wallet) addNotifiedTx(dbtx walletdb.ReadWriteTx, rec *wtxmgr.TxRecord,
	block *wtxmgr.BlockMeta) error {

	ours, err := w.isWalletTx(dbtx, rec)
	if err != nil {
		return err
	}
	if !ours {
		log.Debugf("Skipping transaction %v, which neither pays nor "+
			"spends the wallet", rec.Hash)
		return nil
	}
	return w.addRelevantTx(dbtx, rec, block)
}

// isWalletTx returns whether a transaction is the wallet's: it pays one of the
// wallet's addresses, spends one of its outputs, or is already recorded, as one
// the wallet published is.
func (w *Wallet) isWalletTx(dbtx walletdb.ReadTx, rec *wtxmgr.TxRecord) (bool, error) {
	addrmgrNs := dbtx.ReadBucket(waddrmgrNamespaceKey)
	txmgrNs := dbtx.ReadBucket(wtxmgrNamespaceKey)

	details, err := w.TxStore.TxDetails(txmgrNs, &rec.Hash)
	if err != nil {
		return false, err
	}
	if details != nil {
		return true, nil
	}

	spent, err := w.TxStore.PreviousPkScripts(txmgrNs, rec, nil)
	if err != nil {
		return false, err
	}
	if len(spent) > 0 {
		return true, nil
	}

	for _, output := range rec.MsgTx.TxOut {
		_, addrs, _, err := txscript.ExtractPkScriptAddrs(output.PkScript,
			w.chainParams)
		if err != nil {
			// Non-standard outputs are skipped.
			continue
		}
		for _, addr := range addrs {
			_, err := w.Manager.Address(addrmgrNs, addr)
			if err == nil {
				return true, nil
			}
			if !waddrmgr.IsError(err, waddrmgr.ErrAddressNotFound) {
				return false, err
			}
		}
	}
	return false, nil
}

// sortParentsFirst returns the transaction records ordered so that each comes
// after the ones among them whose outputs it spends, and otherwise as given.
func sortParentsFirst(recs []*wtxmgr.TxRecord) []*wtxmgr.TxRecord {
	byHash := make(map[chainhash.Hash]*wtxmgr.TxRecord, len(recs))
	for _, rec := range recs {
		byHash[rec.Hash] = rec
	}

	sorted := make([]*wtxmgr.TxRecord, 0, len(recs))
	added := make(map[chainhash.Hash]bool, len(recs))
	var add func(rec *wtxmgr.TxRecord)
	add = func(rec *wtxmgr.TxRecord) {
		if added[rec.Hash] {
			return
		}
		added[rec.Hash] = true
		for _, input := range rec.MsgTx.TxIn {
			parent, ok := byHash[input.PreviousOutPoint.Hash]
			if ok {
				add(parent)
			}
		}
		sorted = append(sorted, rec)
	}
	for _, rec := range recs {
		add(rec)
	}
	return sorted
}

// watchNewAddrs has the backend watch the addresses that the wallet derived
// while recording the last transactions.  The backend watches only the
// addresses it was given, so it missed a payment to one, such as to the
// address that CurrentAddress hands out once the ones before it are used,
// until the wallet restarted, and after it too, as the rescan then started
// past the block that confirmed the payment.
func (w *Wallet) watchNewAddrs(chainClient chain.Interface) {
	w.newAddrsMu.Lock()
	addrs := w.newAddrs
	w.newAddrs = nil
	w.newAddrsMu.Unlock()
	if len(addrs) == 0 {
		return
	}
	if err := chainClient.NotifyReceived(addrs); err != nil {
		log.Warnf("Unable to watch the wallet's new addresses: %v", err)
	}
}

// addRelevantTx records a transaction and the outputs it pays the wallet, and
// notifies clients of it. The transaction is the wallet's, one the wallet
// publishes, or one a recovery found, as addNotifiedTx checks for those the
// chain backend reports.
func (w *Wallet) addRelevantTx(dbtx walletdb.ReadWriteTx, rec *wtxmgr.TxRecord, block *wtxmgr.BlockMeta) error {
	addrmgrNs := dbtx.ReadWriteBucket(waddrmgrNamespaceKey)
	txmgrNs := dbtx.ReadWriteBucket(wtxmgrNamespaceKey)

	err := w.TxStore.InsertTx(txmgrNs, rec, block)
	if err != nil {
		return err
	}

	// Check every output to determine whether it is controlled by a wallet
	// key.  If so, mark the output as a credit.
	for i, output := range rec.MsgTx.TxOut {
		_, addrs, _, err := txscript.ExtractPkScriptAddrs(output.PkScript,
			w.chainParams)
		if err != nil {
			// Non-standard outputs are skipped.
			continue
		}
		for _, addr := range addrs {
			ma, err := w.Manager.Address(addrmgrNs, addr)
			if err == nil {
				// TODO: Credits should be added with the
				// account they belong to, so wtxmgr is able to
				// track per-account balances.
				err = w.TxStore.AddCredit(txmgrNs, rec, block, uint32(i),
					ma.Internal())
				if err != nil {
					return err
				}
				err = w.Manager.MarkUsed(addrmgrNs, addr)
				if err != nil {
					return err
				}
				derived, err := w.Manager.MaybeExtendAddress(addrmgrNs, addr)
				if err != nil {
					return err
				}
				w.newAddrsMu.Lock()
				w.newAddrs = append(w.newAddrs, derived...)
				w.newAddrsMu.Unlock()
				log.Debugf("Marked address %v used", addr)
				continue
			}

			// Missing addresses are skipped.  Other errors should
			// be propagated.
			if !waddrmgr.IsError(err, waddrmgr.ErrAddressNotFound) {
				return err
			}
		}
	}

	// Send notification of mined or unmined transaction to any interested
	// clients.
	//
	// TODO: Avoid the extra db hits.
	if block == nil {
		details, err := w.TxStore.UniqueTxDetails(txmgrNs, &rec.Hash, nil)
		if err != nil {
			log.Errorf("Cannot query transaction details for notification: %v", err)
		}

		// It's possible that the transaction was not found within the
		// wallet's set of unconfirmed transactions due to it already
		// being confirmed, so we'll avoid notifying it.
		//
		// TODO(wilmer): ideally we should find the culprit to why we're
		// receiving an additional unconfirmed chain.RelevantTx
		// notification from the chain backend.
		if details != nil {
			w.NtfnServer.notifyUnminedTransaction(dbtx, details)
		}
	} else {
		details, err := w.TxStore.UniqueTxDetails(txmgrNs, &rec.Hash, &block.Block)
		if err != nil {
			log.Errorf("Cannot query transaction details for notification: %v", err)
		}

		// We'll only notify the transaction if it was found within the
		// wallet's set of confirmed transactions.
		if details != nil {
			w.NtfnServer.notifyMinedTransaction(dbtx, details, block)
		}
	}

	return nil
}

// chainConn is an interface that abstracts the chain connection logic required
// to perform a wallet's birthday block sanity check.
type chainConn interface {
	// GetBestBlock returns the hash and height of the best block known to
	// the backend.
	GetBestBlock() (*chainhash.Hash, int32, error)

	// GetBlockHash returns the hash of the block with the given height.
	GetBlockHash(int64) (*chainhash.Hash, error)

	// GetBlockHeader returns the header for the block with the given hash.
	GetBlockHeader(*chainhash.Hash) (*wire.BlockHeader, error)
}

// birthdayStore is an interface that abstracts the wallet's sync-related
// information required to perform a birthday block sanity check.
type birthdayStore interface {
	// Birthday returns the birthday timestamp of the wallet.
	Birthday() time.Time

	// BirthdayBlock returns the birthday block of the wallet. The boolean
	// returned should signal whether the wallet has already verified the
	// correctness of its birthday block.
	BirthdayBlock() (waddrmgr.BlockStamp, bool, error)

	// SetBirthdayBlock updates the birthday block of the wallet to the
	// given block. The boolean can be used to signal whether this block
	// should be sanity checked the next time the wallet starts.
	//
	// NOTE: This should also set the wallet's synced tip to reflect the new
	// birthday block. This will allow the wallet to rescan from this point
	// to detect any potentially missed events.
	SetBirthdayBlock(waddrmgr.BlockStamp) error
}

// walletBirthdayStore is a wrapper around the wallet's database and address
// manager that satisfies the birthdayStore interface.
type walletBirthdayStore struct {
	db      walletdb.DB
	manager *waddrmgr.Manager
}

var _ birthdayStore = (*walletBirthdayStore)(nil)

// Birthday returns the birthday timestamp of the wallet.
func (s *walletBirthdayStore) Birthday() time.Time {
	return s.manager.Birthday()
}

// BirthdayBlock returns the birthday block of the wallet.
func (s *walletBirthdayStore) BirthdayBlock() (waddrmgr.BlockStamp, bool, error) {
	var (
		birthdayBlock         waddrmgr.BlockStamp
		birthdayBlockVerified bool
	)

	err := walletdb.View(s.db, func(tx walletdb.ReadTx) error {
		var err error
		ns := tx.ReadBucket(waddrmgrNamespaceKey)
		birthdayBlock, birthdayBlockVerified, err = s.manager.BirthdayBlock(ns)
		return err
	})

	return birthdayBlock, birthdayBlockVerified, err
}

// SetBirthdayBlock updates the birthday block of the wallet to the
// given block. The boolean can be used to signal whether this block
// should be sanity checked the next time the wallet starts.
//
// NOTE: This should also set the wallet's synced tip to reflect the new
// birthday block. This will allow the wallet to rescan from this point
// to detect any potentially missed events.
func (s *walletBirthdayStore) SetBirthdayBlock(block waddrmgr.BlockStamp) error {
	return walletdb.Update(s.db, func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(waddrmgrNamespaceKey)
		err := s.manager.SetBirthdayBlock(ns, block, true)
		if err != nil {
			return err
		}
		return s.manager.SetSyncedTo(ns, &block)
	})
}

// birthdaySanityCheck is a helper function that ensures a birthday block
// correctly reflects the birthday timestamp within a reasonable timestamp
// delta. It's intended to be run after the wallet establishes its connection
// with the backend, but before it begins syncing. This is done as the second
// part to the wallet's address manager migration where we populate the birthday
// block to ensure we do not miss any relevant events throughout rescans.
// waddrmgr.ErrBirthdayBlockNotSet is returned if the birthday block has not
// been set yet.
func birthdaySanityCheck(chainConn chainConn,
	birthdayStore birthdayStore) (*waddrmgr.BlockStamp, error) {

	// We'll start by fetching our wallet's birthday timestamp and block.
	birthdayTimestamp := birthdayStore.Birthday()
	birthdayBlock, birthdayBlockVerified, err := birthdayStore.BirthdayBlock()
	if err != nil {
		return nil, err
	}

	// If the birthday block has already been verified to be correct, we can
	// exit our sanity check to prevent potentially fetching a better
	// candidate.
	if birthdayBlockVerified {
		log.Debugf("Birthday block has already been verified: "+
			"height=%d, hash=%v", birthdayBlock.Height,
			birthdayBlock.Hash)

		return &birthdayBlock, nil
	}

	// Otherwise, we'll attempt to locate a better one now that we have
	// access to the chain.
	newBirthdayBlock, err := locateBirthdayBlock(chainConn, birthdayTimestamp)
	if err != nil {
		return nil, err
	}

	if err := birthdayStore.SetBirthdayBlock(*newBirthdayBlock); err != nil {
		return nil, err
	}

	return newBirthdayBlock, nil
}
