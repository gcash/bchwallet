// Copyright (c) 2015-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package rpcserver implements the RPC API and is used by the main package to
// start gRPC services.
//
// Full documentation of the API implemented by this package is maintained in a
// language-agnostic document:
//
//	https://github.com/gcash/bchwallet/blob/master/rpc/documentation/api.md
//
// Any API changes must be performed according to the steps listed here:
//
//	https://github.com/gcash/bchwallet/blob/master/rpc/documentation/serverchanges.md
package rpcserver

import (
	"bytes"
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gcash/bchwallet/pymtproto"
	"github.com/gcash/bchwallet/wallet/txauthor"
	"github.com/gcash/bchwallet/wallet/txrules"
	"github.com/gcash/bchwallet/wallet/txsizes"
	"github.com/tyler-smith/go-bip39"
	"google.golang.org/grpc/status"

	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	"github.com/gcash/bchd/chaincfg"
	"github.com/gcash/bchd/chaincfg/chainhash"
	"github.com/gcash/bchd/rpcclient"
	"github.com/gcash/bchd/txscript"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchutil"
	"github.com/gcash/bchutil/hdkeychain"
	"github.com/gcash/bchwallet/bcmr"
	"github.com/gcash/bchwallet/chain"
	"github.com/gcash/bchwallet/internal/cfgutil"
	"github.com/gcash/bchwallet/internal/helpers"
	"github.com/gcash/bchwallet/internal/zero"
	"github.com/gcash/bchwallet/netparams"
	pb "github.com/gcash/bchwallet/rpc/walletrpc"
	"github.com/gcash/bchwallet/waddrmgr"
	"github.com/gcash/bchwallet/wallet"
	"github.com/gcash/bchwallet/walletdb"
)

// Public API version constants
const (
	semverString = "2.4.0"
	semverMajor  = 2
	semverMinor  = 4
	semverPatch  = 0
)

// translateError creates a new gRPC error with an appropiate error code for
// recognized errors.
//
// This function is by no means complete and should be expanded based on other
// known errors.  Any RPC handler not returning a gRPC error (with status.Errorf)
// should return this result instead.
func translateError(err error) error {
	code := errorCode(err)
	return status.Errorf(code, "%s", err.Error())
}

func errorCode(err error) codes.Code {
	// waddrmgr.IsError is convenient, but not granular enough when the
	// underlying error has to be checked.  Unwrap the underlying error
	// if it exists.
	if e, ok := err.(waddrmgr.ManagerError); ok {
		// For these waddrmgr error codes, the underlying error isn't
		// needed to determine the grpc error code.
		switch e.ErrorCode {
		case waddrmgr.ErrWrongPassphrase: // public and private
			return codes.InvalidArgument
		case waddrmgr.ErrAccountNotFound:
			return codes.NotFound
		case waddrmgr.ErrInvalidAccount: // reserved account
			return codes.InvalidArgument
		case waddrmgr.ErrDuplicateAccount:
			return codes.AlreadyExists
		}

		err = e.Err
	}

	var tooLarge txauthor.TooLargeError
	var funds txauthor.InsufficientFundsError
	switch {
	case errors.As(err, &tooLarge), errors.As(err, &funds):
		return codes.FailedPrecondition
	case errors.Is(err, wallet.ErrTokenSend):
		return codes.InvalidArgument
	case errors.Is(err, wallet.ErrTokenBurn):
		return codes.FailedPrecondition
	}

	switch err {
	case wallet.ErrLoaded:
		return codes.FailedPrecondition
	case walletdb.ErrDbNotOpen:
		return codes.Aborted
	case walletdb.ErrDbExists:
		return codes.AlreadyExists
	case walletdb.ErrDbDoesNotExist:
		return codes.NotFound
	case hdkeychain.ErrInvalidSeedLen:
		return codes.InvalidArgument
	default:
		return codes.Unknown
	}
}

// versionServer provides RPC clients with the ability to query the RPC server
// version.
type versionServer struct {
}

// walletServer provides wallet services for RPC clients.  Its wallet changes
// when a client closes the wallet and opens one again, even while calls run,
// so it is read atomically.
type walletServer struct {
	ready  uint32 // atomic
	wallet atomic.Pointer[wallet.Wallet]

	// jppRequests holds when each JSON Payment Protocol request that
	// DownloadPaymentRequest returned expires, by its payment URL, so that
	// PostPayment pays one with that protocol for a client that predates
	// PostPaymentRequest's protocol field.  It is guarded by jppMtx.
	jppMtx      sync.Mutex
	jppRequests map[string]time.Time
}

// loaderServer provides RPC clients with the ability to load and close wallets,
// as well as establishing a RPC connection to a bchd consensus server.
type loaderServer struct {
	ready     uint32 // atomic
	loader    *wallet.Loader
	activeNet *netparams.Params
	rpcClient *chain.RPCClient
	mu        sync.Mutex
}

// Implementations of each service that every server shared, before each got
// services of its own.  The version service, which has no state, still is.
var (
	versionService versionServer
	//lint:ignore U1000 kept from when every server shared it.
	walletService walletServer
	//lint:ignore U1000 kept from when every server shared it.
	loaderService loaderServer
)

// services are the implementations of the wallet and loader services of one
// server.  Each server has its own, so that a run of the wallet in a process
// that runs it again starts with services of its own, which calls that
// outlive an earlier run can't reach.
type services struct {
	wallet *walletServer
	loader *loaderServer
}

var (
	servicesMtx sync.Mutex

	// servicesByServer holds the services of each server, from
	// RegisterServices until StopServices.
	servicesByServer = make(map[*grpc.Server]*services)

	// lastServices are the services RegisterServices registered last, which
	// ServiceReady checks.
	lastServices *services
)

// RegisterServices registers implementations of each gRPC service and registers
// it with the server.  Not all service are ready to be used after registration.
// The server gets implementations of its own, which the functions that start
// and stop the services find by the server.
func RegisterServices(server *grpc.Server) {
	svcs := &services{wallet: &walletServer{}, loader: &loaderServer{}}
	servicesMtx.Lock()
	servicesByServer[server] = svcs
	lastServices = svcs
	servicesMtx.Unlock()

	pb.RegisterVersionServiceServer(server, &versionService)
	pb.RegisterWalletServiceServer(server, svcs.wallet)
	pb.RegisterWalletLoaderServiceServer(server, svcs.loader)
}

// servicesOf returns the services of server, or nil when it has none, because
// RegisterServices didn't register them or StopServices dropped them.
func servicesOf(server *grpc.Server) *services {
	servicesMtx.Lock()
	defer servicesMtx.Unlock()
	return servicesByServer[server]
}

// serviceMap finds each service, by its name, among the services of a server.
var serviceMap = map[string]func(*services) interface{}{
	"walletrpc.VersionService":      func(*services) interface{} { return &versionService },
	"walletrpc.WalletService":       func(s *services) interface{} { return s.wallet },
	"walletrpc.WalletLoaderService": func(s *services) interface{} { return s.loader },
}

// ServiceReady returns nil when the service is ready and a gRPC error when not.
// It checks the services that RegisterServices registered last.
//
// Deprecated: Use ServiceReadyFor with the service implementation of the call,
// which checks the services of the call's server rather than of the last one,
// since a process that runs the wallet again runs another server.
func ServiceReady(service string) error {
	find, ok := serviceMap[service]
	if !ok {
		return status.Errorf(codes.Unimplemented, "service %s not found", service)
	}
	servicesMtx.Lock()
	svcs := lastServices
	servicesMtx.Unlock()
	if svcs == nil {
		return status.Errorf(codes.FailedPrecondition, "service %v is not ready", service)
	}
	return ServiceReadyFor(service, find(svcs))
}

// ServiceReadyFor returns nil when srv, the implementation of service that a
// server's interceptor gets with a call, is ready, and a gRPC error when not.
func ServiceReadyFor(service string, srv interface{}) error {
	type readyChecker interface {
		checkReady() bool
	}
	if r, ok := srv.(readyChecker); ok && !r.checkReady() {
		return status.Errorf(codes.FailedPrecondition, "service %v is not ready", service)
	}
	return nil
}

func (*versionServer) Version(ctx context.Context, req *pb.VersionRequest) (*pb.VersionResponse, error) {
	return &pb.VersionResponse{
		VersionString: semverString,
		Major:         semverMajor,
		Minor:         semverMinor,
		Patch:         semverPatch,
	}, nil
}

// StartWalletService makes the WalletService of server serve wallet, and marks
// it ready.  It is called with each wallet that is loaded, also one loaded
// again after StopWalletService.
func StartWalletService(server *grpc.Server, wallet *wallet.Wallet) {
	svcs := servicesOf(server)
	if svcs == nil {
		return
	}
	svcs.wallet.wallet.Store(wallet)
	atomic.StoreUint32(&svcs.wallet.ready, 1)
}

// StopWalletService marks the WalletService of server not ready, for when its
// wallet is unloaded, so that calls fail until StartWalletService gives it a
// wallet again.
func StopWalletService(server *grpc.Server) {
	if svcs := servicesOf(server); svcs != nil {
		atomic.StoreUint32(&svcs.wallet.ready, 0)
	}
}

// StopServices marks the services of server not ready and drops them, and stops
// the consensus RPC client that StartConsensusRPC started, if any, so that
// none of them outlives the server in a process that runs the wallet again.  It
// must only be called once the gRPC server is stopped and its handlers have
// returned, or have been given up on.
func StopServices(server *grpc.Server) {
	servicesMtx.Lock()
	svcs := servicesByServer[server]
	delete(servicesByServer, server)
	if lastServices == svcs {
		lastServices = nil
	}
	servicesMtx.Unlock()
	if svcs == nil {
		return
	}

	atomic.StoreUint32(&svcs.wallet.ready, 0)
	atomic.StoreUint32(&svcs.loader.ready, 0)
	svcs.loader.mu.Lock()
	rpcClient := svcs.loader.rpcClient
	svcs.loader.rpcClient = nil
	svcs.loader.mu.Unlock()
	if rpcClient != nil {
		rpcClient.Stop()
		rpcClient.WaitForShutdown()
	}
}

func (s *walletServer) checkReady() bool {
	return atomic.LoadUint32(&s.ready) != 0
}

func (s *walletServer) Ping(ctx context.Context, req *pb.PingRequest) (*pb.PingResponse, error) {
	return &pb.PingResponse{}, nil
}

// peerReporter is a chain backend that reports its peers, as the SPV backend
// does.
type peerReporter interface {
	PeerInfo() (count int, bestHeight int32)
}

func (s *walletServer) Network(ctx context.Context, req *pb.NetworkRequest) (
	*pb.NetworkResponse, error) {

	chainClient := s.wallet.Load().ChainClient()
	if chainClient == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"chain client not available yet")
	}

	bestHash, bestHeight, err := chainClient.GetBestBlock()
	if err != nil {
		return nil, err
	}

	resp := &pb.NetworkResponse{
		ActiveNetwork: uint32(s.wallet.Load().ChainParams().Net),
		BestBlock:     bestHash.String(),
		BestHeight:    bestHeight,
		SyncedTo:      s.wallet.Load().Manager.SyncedTo().Height,
		ChainCurrent:  chainClient.IsCurrent(),
	}
	if p, ok := chainClient.(peerReporter); ok {
		count, peerBestHeight := p.PeerInfo()
		resp.PeerCount = uint32(count)
		resp.PeerBestHeight = peerBestHeight
	}
	return resp, nil
}

// peerDropper is a chain backend whose peers' connections can be made again.
type peerDropper interface {
	DisconnectPeers()
}

func (s *walletServer) NetworkChanged(ctx context.Context, req *pb.NetworkChangedRequest) (
	*pb.NetworkChangedResponse, error) {

	chainClient := s.wallet.Load().ChainClient()
	if chainClient == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"chain client not available yet")
	}
	if p, ok := chainClient.(peerDropper); ok {
		p.DisconnectPeers()
	}
	return &pb.NetworkChangedResponse{}, nil
}

func (s *walletServer) AccountNumber(ctx context.Context, req *pb.AccountNumberRequest) (
	*pb.AccountNumberResponse, error) {

	accountNum, err := s.wallet.Load().AccountNumber(waddrmgr.KeyScopeBIP0044, req.AccountName)
	if err != nil {
		return nil, translateError(err)
	}

	return &pb.AccountNumberResponse{AccountNumber: accountNum}, nil
}

func (s *walletServer) Accounts(ctx context.Context, req *pb.AccountsRequest) (
	*pb.AccountsResponse, error) {

	resp, err := s.wallet.Load().Accounts(waddrmgr.KeyScopeBIP0044)
	if err != nil {
		return nil, translateError(err)
	}
	accounts := make([]*pb.AccountsResponse_Account, len(resp.Accounts))
	for i := range resp.Accounts {
		a := &resp.Accounts[i]
		accounts[i] = &pb.AccountsResponse_Account{
			AccountNumber:    a.AccountNumber,
			AccountName:      a.AccountName,
			TotalBalance:     int64(a.TotalBalance),
			ExternalKeyCount: a.ExternalKeyCount,
			InternalKeyCount: a.InternalKeyCount,
			ImportedKeyCount: a.ImportedKeyCount,
		}
	}
	return &pb.AccountsResponse{
		Accounts:           accounts,
		CurrentBlockHash:   resp.CurrentBlockHash[:],
		CurrentBlockHeight: resp.CurrentBlockHeight,
	}, nil
}

func (s *walletServer) RenameAccount(ctx context.Context, req *pb.RenameAccountRequest) (
	*pb.RenameAccountResponse, error) {

	err := s.wallet.Load().RenameAccount(waddrmgr.KeyScopeBIP0044, req.AccountNumber, req.NewName)
	if err != nil {
		return nil, translateError(err)
	}

	return &pb.RenameAccountResponse{}, nil
}

func (s *walletServer) NextAccount(ctx context.Context, req *pb.NextAccountRequest) (
	*pb.NextAccountResponse, error) {

	defer zero.Bytes(req.Passphrase)

	if req.AccountName == "" {
		return nil, status.Errorf(codes.InvalidArgument, "account name may not be empty")
	}

	lock := make(chan time.Time, 1)
	defer func() {
		lock <- time.Time{} // send matters, not the value
	}()
	err := s.wallet.Load().Unlock(req.Passphrase, lock)
	if err != nil {
		return nil, translateError(err)
	}

	account, err := s.wallet.Load().NextAccount(waddrmgr.KeyScopeBIP0044, req.AccountName)
	if err != nil {
		return nil, translateError(err)
	}

	return &pb.NextAccountResponse{AccountNumber: account}, nil
}

func (s *walletServer) NextAddress(ctx context.Context, req *pb.NextAddressRequest) (
	*pb.NextAddressResponse, error) {

	var (
		addr bchutil.Address
		err  error
	)
	switch req.Kind {
	case pb.NextAddressRequest_BIP0044_EXTERNAL:
		addr, err = s.wallet.Load().NewAddress(req.Account, waddrmgr.KeyScopeBIP0044)
	case pb.NextAddressRequest_BIP0044_INTERNAL:
		addr, err = s.wallet.Load().NewChangeAddress(req.Account, waddrmgr.KeyScopeBIP0044)
	default:
		return nil, status.Errorf(codes.InvalidArgument, "kind=%v", req.Kind)
	}
	if err != nil {
		return nil, translateError(err)
	}

	address, err := encodeAddress(addr, req.TokenAware)
	if err != nil {
		return nil, err
	}
	return &pb.NextAddressResponse{Address: address}, nil
}

func (s *walletServer) CurrentAddress(ctx context.Context, req *pb.CurrentAddressRequest) (
	*pb.CurrentAddressResponse, error) {

	w := s.wallet.Load()
	addr, err := w.CurrentAddress(req.Account, waddrmgr.KeyScopeBIP0044)
	if err != nil {
		return nil, translateError(err)
	}

	address, err := encodeAddress(addr, req.TokenAware)
	if err != nil {
		return nil, err
	}
	legacy, err := legacyAddress(addr, w.ChainParams())
	if err != nil {
		return nil, err
	}
	return &pb.CurrentAddressResponse{Address: address, LegacyAddress: legacy},
		nil
}

// legacyAddress returns the legacy encoding of addr, a 1 address on mainnet, or
// an empty string if addr isn't pay-to-pubkey-hash. The wallet's own addresses
// all are, and a legacy script address is one clients refuse to pay, as it may
// be a BTC one.
func legacyAddress(addr bchutil.Address, params *chaincfg.Params) (string, error) {
	if _, ok := addr.(*bchutil.AddressPubKeyHash); !ok {
		return "", nil
	}
	legacy, err := bchutil.NewLegacyAddressPubKeyHash(addr.ScriptAddress(), params)
	if err != nil {
		return "", status.Errorf(codes.Internal,
			"address %v has no legacy form: %v", addr, err)
	}
	return legacy.EncodeAddress(), nil
}

// encodeAddress returns the string encoding of addr, in its token-aware form if
// tokenAware is true.
func encodeAddress(addr bchutil.Address, tokenAware bool) (string, error) {
	if !tokenAware {
		return addr.EncodeAddress(), nil
	}
	t, ok := addr.(bchutil.TokenAwareAddress)
	if !ok {
		return "", status.Errorf(codes.Internal,
			"address %v has no token-aware form", addr)
	}
	return t.EncodeCashAddress(true), nil
}

func (s *walletServer) ImportPrivateKey(ctx context.Context, req *pb.ImportPrivateKeyRequest) (
	*pb.ImportPrivateKeyResponse, error) {

	defer zero.Bytes(req.Passphrase)

	wif, err := bchutil.DecodeWIF(req.PrivateKeyWif)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"Invalid WIF-encoded private key: %v", err)
	}

	lock := make(chan time.Time, 1)
	defer func() {
		lock <- time.Time{} // send matters, not the value
	}()
	err = s.wallet.Load().Unlock(req.Passphrase, lock)
	if err != nil {
		return nil, translateError(err)
	}

	// At the moment, only the special-cased import account can be used to
	// import keys.
	if req.Account != waddrmgr.ImportedAddrAccount {
		return nil, status.Errorf(codes.InvalidArgument,
			"Only the imported account accepts private key imports")
	}

	_, err = s.wallet.Load().ImportPrivateKey(waddrmgr.KeyScopeBIP0044, wif, nil, req.Rescan)
	if err != nil {
		return nil, translateError(err)
	}

	return &pb.ImportPrivateKeyResponse{}, nil
}

func (s *walletServer) Balance(ctx context.Context, req *pb.BalanceRequest) (
	*pb.BalanceResponse, error) {

	account := req.AccountNumber
	reqConfs := req.RequiredConfirmations
	bals, err := s.wallet.Load().CalculateAccountBalances(account, reqConfs)
	if err != nil {
		return nil, translateError(err)
	}

	// TODO: Spendable currently includes multisig outputs that may not
	// actually be spendable without additional keys.
	resp := &pb.BalanceResponse{
		Total:          int64(bals.Total),
		Spendable:      int64(bals.Spendable),
		ImmatureReward: int64(bals.ImmatureReward),
	}
	return resp, nil
}

func (s *walletServer) TokenBalances(ctx context.Context, req *pb.TokenBalancesRequest) (
	*pb.TokenBalancesResponse, error) {

	bals, err := s.wallet.Load().TokenBalances(req.AccountNumber,
		req.RequiredConfirmations)
	if err != nil {
		return nil, translateError(err)
	}
	return &pb.TokenBalancesResponse{Balances: marshalTokenBalances(bals)}, nil
}

func (s *walletServer) TokenMetadata(ctx context.Context, req *pb.TokenMetadataRequest) (
	*pb.TokenMetadataResponse, error) {

	categories := make([]chainhash.Hash, len(req.Categories))
	for i, category := range req.Categories {
		hash, err := chainhash.NewHashFromStr(category)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "category: %v", err)
		}
		categories[i] = *hash
	}

	// With no chain client there's nothing to say yet, which isn't an error.
	manager := s.wallet.Load().TokenMetadata()
	if manager == nil {
		return &pb.TokenMetadataResponse{}, nil
	}
	var infos []bcmr.TokenInfo
	if req.Peek {
		infos = manager.Peek(categories)
	} else {
		infos = manager.Tokens(categories)
	}
	var nftTypes func(chainhash.Hash) map[string]bcmr.NFTType
	if req.IncludeNftTypes {
		nftTypes = manager.NFTTypes
	}
	return &pb.TokenMetadataResponse{Tokens: marshalTokenInfos(infos, nftTypes)}, nil
}

func (s *walletServer) RefreshTokenMetadata(ctx context.Context, req *pb.RefreshTokenMetadataRequest) (
	*pb.RefreshTokenMetadataResponse, error) {

	category, err := chainhash.NewHashFromStr(req.Category)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "category: %v", err)
	}
	manager := s.wallet.Load().TokenMetadata()
	if manager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "the wallet has no chain client")
	}
	if err := manager.Refresh(*category); errors.Is(err, bcmr.ErrNoGateway) {
		return nil, status.Errorf(codes.ResourceExhausted, "%v", err)
	}
	return &pb.RefreshTokenMetadataResponse{}, nil
}

func (s *walletServer) ForgetToken(ctx context.Context, req *pb.ForgetTokenRequest) (
	*pb.ForgetTokenResponse, error) {

	category, err := chainhash.NewHashFromStr(req.Category)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "category: %v", err)
	}
	manager := s.wallet.Load().TokenMetadata()
	if manager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "the wallet has no chain client")
	}
	manager.Forget(*category)
	return &pb.ForgetTokenResponse{}, nil
}

func (s *walletServer) TokenIcon(ctx context.Context, req *pb.TokenIconRequest) (
	*pb.TokenIconResponse, error) {

	manager := s.wallet.Load().TokenMetadata()
	if manager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "the wallet has no chain client")
	}
	if req.UserAction {
		ctx = bcmr.UserAction(ctx)
	}
	data, err := manager.Icon(ctx, req.Uri)
	if errors.Is(err, bcmr.ErrNoGateway) {
		return nil, status.Errorf(codes.ResourceExhausted, "%v", err)
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "%v", err)
	}
	return &pb.TokenIconResponse{Data: data}, nil
}

// marshalTokenInfos returns the tokens as the API has them, with their NFT types
// if nftTypes is there to read them.
func marshalTokenInfos(infos []bcmr.TokenInfo,
	nftTypes func(chainhash.Hash) map[string]bcmr.NFTType) []*pb.TokenMetadataResponse_Token {

	tokens := make([]*pb.TokenMetadataResponse_Token, len(infos))
	for i := range infos {
		info := &infos[i]
		token := &pb.TokenMetadataResponse_Token{
			Category:      info.Category.String(),
			Status:        pb.TokenMetadataResponse_Status(info.Status),
			Known:         info.Known,
			LoadsByItself: info.InHints,
			LookAlike:     info.LookAlike,
			Burned:        info.Burned,

			PublicationStale: info.Stale,
			RegistryChanged:  info.RegistryChanged,
			RegistryFailed:   info.RegistryFailed,
			ReservedSymbol:   info.ReservedSymbol,
			ReservedName:     info.ReservedName,
			KnownSymbol:      info.KnownSymbol,
		}
		if m := info.Metadata; m != nil {
			token.HasMetadata = true
			token.Name, token.Description, token.Symbol = m.Name, m.Description, m.Symbol
			token.Decimals = uint32(m.Decimals)
			token.IconUri, token.WebUri = m.IconURI, m.WebURI
			token.NftTypeCount = uint32(m.NFTTypeCount)
			if nftTypes == nil || m.NFTTypeCount == 0 {
				tokens[i] = token
				continue
			}
			types := nftTypes(info.Category)
			commitments := make([]string, 0, len(types))
			for commitment := range types {
				commitments = append(commitments, commitment)
			}
			sort.Strings(commitments)
			for _, commitment := range commitments {
				nft := types[commitment]
				token.NftTypes = append(token.NftTypes, &pb.TokenMetadataResponse_NftType{
					Commitment:  commitment,
					Name:        nft.Name,
					Description: nft.Description,
					IconUri:     nft.IconURI,
					Attributes:  nft.Attributes,
					ImageUri:    nft.ImageURI,
				})
			}
		}
		tokens[i] = token
	}
	return tokens
}

// confirmed checks whether a transaction at height txHeight has met minconf
// confirmations for a blockchain at height curHeight.
//
//lint:ignore U1000 retained for future minconf-aware RPC handlers.
func confirmed(minconf, txHeight, curHeight int32) bool {
	return confirms(txHeight, curHeight) >= minconf
}

// confirms returns the number of confirmations for a transaction in a block at
// height txHeight (or -1 for an unconfirmed tx) given the chain height
// curHeight.
//
//lint:ignore U1000 retained for future minconf-aware RPC handlers.
func confirms(txHeight, curHeight int32) int32 {
	switch {
	case txHeight == -1, txHeight > curHeight:
		return 0
	default:
		return curHeight - txHeight + 1
	}
}

func (s *walletServer) FundTransaction(ctx context.Context, req *pb.FundTransactionRequest) (
	*pb.FundTransactionResponse, error) {

	policy := wallet.OutputSelectionPolicy{
		Account:                  req.Account,
		RequiredConfirmations:    req.RequiredConfirmations,
		IncludeImmatureCoinbases: req.IncludeImmatureCoinbases,
	}
	unspentOutputs, err := s.wallet.Load().UnspentOutputs(policy)
	if err != nil {
		return nil, translateError(err)
	}

	selectedOutputs := make([]*pb.FundTransactionResponse_PreviousOutput, 0, len(unspentOutputs))
	var totalAmount bchutil.Amount
	for _, output := range unspentOutputs {
		selectedOutputs = append(selectedOutputs, &pb.FundTransactionResponse_PreviousOutput{
			TransactionHash: output.OutPoint.Hash[:],
			OutputIndex:     output.OutPoint.Index,
			Amount:          output.Output.Value,
			PkScript:        output.Output.PkScript,
			ReceiveTime:     output.ReceiveTime.Unix(),
			FromCoinbase:    output.OutputKind == wallet.OutputKindCoinbase,
		})
		totalAmount += bchutil.Amount(output.Output.Value)

		if req.TargetAmount != 0 && totalAmount > bchutil.Amount(req.TargetAmount) {
			break
		}
	}

	var changeScript []byte
	if req.IncludeChangeScript && totalAmount > bchutil.Amount(req.TargetAmount) {
		changeAddr, err := s.wallet.Load().NewChangeAddress(req.Account, waddrmgr.KeyScopeBIP0044)
		if err != nil {
			return nil, translateError(err)
		}
		changeScript, err = txscript.PayToAddrScript(changeAddr)
		if err != nil {
			return nil, translateError(err)
		}
	}

	return &pb.FundTransactionResponse{
		SelectedOutputs: selectedOutputs,
		TotalAmount:     int64(totalAmount),
		ChangePkScript:  changeScript,
	}, nil
}

// maxTxFee is the highest fee that CreateTransaction and SweepAccount put on a
// transaction, the default --maxtxfee of bchd and BCHN, which catches a fee
// rate entered wrong.
const maxTxFee = bchutil.Amount(bchutil.SatoshiPerBitcoin / 10)

// decodeAddress decodes an address to pay for the wallet's network.  A raw
// public key is refused, and so is a legacy address for another network,
// which older versions of bchutil decoded.
func decodeAddress(address string, params *chaincfg.Params) (bchutil.Address, error) {
	addr, err := bchutil.DecodeAddress(address, params)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid address %q: %v", address, err)
	}
	switch a := addr.(type) {
	case *bchutil.AddressPubKey:
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid address %q: a public key is not an address", address)
	case *bchutil.LegacyAddressPubKeyHash, *bchutil.LegacyAddressScriptHash:
		if !a.IsForNet(params) {
			return nil, status.Errorf(codes.InvalidArgument,
				"invalid address %q: not for %s", address, params.Name)
		}
	}
	return addr, nil
}

// feeRate returns the fee rate in satoshis per kB that a request asks for: the
// minimum relay fee when it is 0, and an error when it is below that, since
// nodes would not relay the transaction.
func feeRate(satPerKb uint32) (bchutil.Amount, error) {
	rate := bchutil.Amount(satPerKb)
	switch {
	case rate == 0:
		return txrules.DefaultRelayFeePerKb, nil
	case rate < txrules.DefaultRelayFeePerKb:
		return 0, status.Errorf(codes.InvalidArgument,
			"fee rate of %d satoshis per kB is below the minimum relay fee of %d",
			satPerKb, int64(txrules.DefaultRelayFeePerKb))
	}
	return rate, nil
}

// checkFee returns an error when fee is above maxTxFee.
func checkFee(fee bchutil.Amount) error {
	if fee > maxTxFee {
		return status.Errorf(codes.InvalidArgument,
			"fee of %v is above the maximum of %v", fee, maxTxFee)
	}
	return nil
}

// requestOutputs returns the outputs that pay a request's outputs, which must
// pay addresses for the wallet's network amounts that nodes relay: at least
// the dust limit and at most the money supply.
func requestOutputs(outs []*pb.CreateTransactionRequest_Output,
	params *chaincfg.Params) ([]*wire.TxOut, []*wire.OutPoint, error) {

	if len(outs) == 0 {
		return nil, nil, status.Errorf(codes.InvalidArgument, "no outputs")
	}
	outputs := make([]*wire.TxOut, 0, len(outs))
	nfts := make([]*wire.OutPoint, 0, len(outs))
	for _, out := range outs {
		addr, err := decodeAddress(out.Address, params)
		if err != nil {
			return nil, nil, err
		}
		script, err := txscript.PayToAddrScript(addr)
		if err != nil {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"invalid address %q: %v", out.Address, err)
		}
		txOut := wire.NewTxOut(out.Amount, script, wire.TokenData{})

		// The wallet checks the dust of an output with tokens, once it
		// knows the NFT the output sends.
		var nft *wire.OutPoint
		if out.Token != nil {
			nft, err = requestTokens(out, addr, &txOut.TokenData)
			if err != nil {
				return nil, nil, err
			}
		} else if err := txrules.CheckOutput(txOut, txrules.DefaultRelayFeePerKb); err != nil {
			return nil, nil, status.Errorf(codes.InvalidArgument,
				"output of %d satoshis to %s: %v", out.Amount, out.Address, err)
		}
		outputs = append(outputs, txOut)
		nfts = append(nfts, nft)
	}
	return outputs, nfts, nil
}

// requestTokens sets token to the fungible tokens that an output of a
// CreateTransaction request sends to addr, and returns the outpoint of the NFT
// it sends, or nil.
func requestTokens(out *pb.CreateTransactionRequest_Output,
	addr bchutil.Address, token *wire.TokenData) (*wire.OutPoint, error) {

	if t, ok := addr.(bchutil.TokenAwareAddress); !ok || !t.IsTokenAware() {
		return nil, status.Errorf(codes.InvalidArgument,
			"tokens need a token-aware address, not %s", out.Address)
	}
	if out.Amount < 0 || out.Amount > bchutil.MaxSatoshi {
		return nil, status.Errorf(codes.InvalidArgument,
			"output of %d satoshis to %s: out of range", out.Amount,
			out.Address)
	}
	category, err := parseCategory(out.Token.Category)
	if err != nil {
		return nil, err
	}
	if out.Token.Amount > wire.MAX_FT_AMOUNT {
		return nil, status.Errorf(codes.InvalidArgument,
			"token amount %d is more than can exist", out.Token.Amount)
	}
	token.CategoryID = *category
	if out.Token.Amount > 0 {
		token.Amount = out.Token.Amount
		token.BitField = wire.HAS_AMOUNT
	}

	if len(out.Token.NftTransactionHash) == 0 {
		if out.Token.Amount == 0 {
			return nil, status.Errorf(codes.InvalidArgument,
				"the tokens of an output need a fungible amount or "+
					"an NFT")
		}
		return nil, nil
	}
	hash, err := chainhash.NewHash(out.Token.NftTransactionHash)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid NFT transaction hash: %v", err)
	}
	return wire.NewOutPoint(hash, out.Token.NftOutputIndex), nil
}

// sweepOutput returns the output that sweeps total, spent by numInputs
// inputs, to script at the fee rate, and the fee it leaves.  It returns an
// error when there is nothing to sweep, or too little to pay the fee and keep
// the output above the dust limit.
func sweepOutput(script []byte, numInputs int, total, rate bchutil.Amount) (
	*wire.TxOut, bchutil.Amount, error) {

	if numInputs == 0 {
		return nil, 0, status.Errorf(codes.FailedPrecondition,
			"no outputs to sweep")
	}
	out := wire.NewTxOut(0, script, wire.TokenData{})
	size := txsizes.EstimateSerializeSize(numInputs, []*wire.TxOut{out}, false)
	fee := txrules.FeeForSerializeSize(rate, size)
	if err := checkFee(fee); err != nil {
		return nil, 0, err
	}
	out.Value = int64(total - fee)
	if err := txrules.CheckOutput(out, txrules.DefaultRelayFeePerKb); err != nil {
		return nil, 0, status.Errorf(codes.FailedPrecondition,
			"%v is too little to sweep with a fee of %v", total, fee)
	}
	return out, fee, nil
}

func (s *walletServer) CreateTransaction(ctx context.Context, req *pb.CreateTransactionRequest) (
	*pb.CreateTransactionResponse, error) {

	if req.RequiredConfirmations < 0 {
		return nil, status.Errorf(codes.InvalidArgument,
			"required confirmations may not be negative")
	}
	rate, err := feeRate(req.SatPerKbFee)
	if err != nil {
		return nil, err
	}
	outputs, nfts, err := requestOutputs(req.Outputs, s.wallet.Load().ChainParams())
	if err != nil {
		return nil, err
	}

	authoredTx, err := s.wallet.Load().CreateUnsignedTx(req.Account, outputs, nfts,
		req.RequiredConfirmations, rate)
	if err != nil {
		errorTrailer(ctx, err)
		return nil, translateError(err)
	}
	created, err := describeAuthored(authoredTx, s.wallet.Load().ChainParams())
	if err != nil {
		return nil, err
	}

	return &pb.CreateTransactionResponse{
		SerializedTransaction: created.serialized,
		InputValues:           created.inputValues,
		Fee:                   created.fee,
		Outputs:               created.outputs,
	}, nil
}

// errorTrailer tells the client of a call that failed with err, in the call's
// trailer, why a send failed where a client acts on it, so that it needn't read
// the message or take one FailedPrecondition for another: too-large set to
// true if the transaction would be larger than nodes relay, and, if the wallet
// has too little to pay it, what it needs and has, in satoshis, as
// needed-satoshis and available-satoshis, so that it can say how much is
// missing.
func errorTrailer(ctx context.Context, err error) {
	var tooLarge txauthor.TooLargeError
	var funds txauthor.InsufficientFundsError
	var md metadata.MD
	switch {
	case errors.As(err, &tooLarge):
		md = metadata.Pairs("too-large", "true")
	case errors.As(err, &funds):
		md = metadata.Pairs(
			"needed-satoshis", strconv.FormatInt(int64(funds.Need), 10),
			"available-satoshis", strconv.FormatInt(int64(funds.Have), 10))
	default:
		return
	}
	// Called directly, not through a server, the call has no trailer.
	_ = grpc.SetTrailer(ctx, md)
}

// authored is a transaction the wallet created, as a response gives it.
type authored struct {
	serialized  []byte
	inputValues []int64
	fee         int64
	outputs     []*pb.CreatedOutput
}

// describeAuthored returns tx serialized, with its input values, its fee, which
// checkFee is to pass, and its outputs described.
func describeAuthored(tx *txauthor.AuthoredTx, params *chaincfg.Params) (
	*authored, error) {

	var serializedTx bytes.Buffer
	err := tx.Tx.BchEncode(&serializedTx, wire.ProtocolVersion, wire.BaseEncoding)
	if err != nil {
		return nil, err
	}

	var inputValues []int64
	totalIn := int64(0)
	for _, val := range tx.PrevInputValues {
		sats := int64(val.ToUnit(bchutil.AmountSatoshi))
		totalIn += sats
		inputValues = append(inputValues, sats)
	}
	totalOut := int64(0)
	for _, out := range tx.Tx.TxOut {
		totalOut += out.Value
	}
	if err := checkFee(bchutil.Amount(totalIn - totalOut)); err != nil {
		return nil, err
	}

	outputs, err := createdOutputs(tx.Tx, tx.Change, params)
	if err != nil {
		return nil, err
	}
	return &authored{
		serialized:  serializedTx.Bytes(),
		inputValues: inputValues,
		fee:         totalIn - totalOut,
		outputs:     outputs,
	}, nil
}

func (s *walletServer) SweepTokens(ctx context.Context, req *pb.SweepTokensRequest) (
	*pb.SweepTokensResponse, error) {

	rate, err := feeRate(req.SatPerKbFee)
	if err != nil {
		return nil, err
	}
	params := s.wallet.Load().ChainParams()
	addr, err := decodeAddress(req.SweepToAddress, params)
	if err != nil {
		return nil, err
	}
	if t, ok := addr.(bchutil.TokenAwareAddress); !ok || !t.IsTokenAware() {
		return nil, status.Errorf(codes.InvalidArgument,
			"tokens need a token-aware address, not %s", req.SweepToAddress)
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid address %q: %v", req.SweepToAddress, err)
	}
	category, err := parseCategory(req.Category)
	if err != nil {
		return nil, err
	}

	var nfts []wire.OutPoint
	switch req.Kind {
	case pb.SweepTokensRequest_FUNGIBLE:
		if len(req.Nfts) > 0 || req.AllNfts {
			return nil, status.Errorf(codes.InvalidArgument,
				"a sweep of fungible tokens names no NFTs")
		}
	case pb.SweepTokensRequest_NFTS:
		// All of them are asked for by all_nfts, never by an empty
		// list, which a client can send by mistake.
		if req.AllNfts == (len(req.Nfts) > 0) {
			return nil, status.Errorf(codes.InvalidArgument,
				"a sweep of NFTs names them or asks for all of them")
		}
		for _, op := range req.Nfts {
			hash, err := chainhash.NewHash(op.TransactionHash)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument,
					"invalid NFT transaction hash: %v", err)
			}
			nfts = append(nfts, *wire.NewOutPoint(hash, op.OutputIndex))
		}
	default:
		// KIND_UNSPECIFIED among them, as a request that left the kind
		// out isn't taken for a sweep of the whole fungible amount.
		return nil, status.Errorf(codes.InvalidArgument,
			"unknown kind of sweep %v", req.Kind)
	}

	// As SweepAccount, it spends unconfirmed outputs too, as a send that
	// had to wait for them would leave the user waiting for no reason.
	sweep, err := s.wallet.Load().SweepTokens(req.Account, *category, nfts,
		req.AllNfts, script, 0, rate)
	if err != nil {
		errorTrailer(ctx, err)
		return nil, translateError(err)
	}
	created, err := describeAuthored(sweep.Tx, params)
	if err != nil {
		return nil, err
	}

	return &pb.SweepTokensResponse{
		SerializedTransaction: created.serialized,
		InputValues:           created.inputValues,
		Fee:                   created.fee,
		Outputs:               created.outputs,
		SentFungible:          sweep.SentFungible,
		SentNfts:              uint32(sweep.SentNFTs),
		LeftFungible:          sweep.LeftFungible,
		LeftNfts:              uint32(sweep.LeftNFTs),
	}, nil
}

// parseCategory returns the category of tokens in hex, in the byte order of
// transaction IDs.
func parseCategory(hex string) (*chainhash.Hash, error) {
	if len(hex) != 2*chainhash.HashSize {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid token category %q", hex)
	}
	category, err := chainhash.NewHashFromStr(hex)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid token category %q: %v", hex, err)
	}
	return category, nil
}

// createdOutputs describes the outputs of tx, which the wallet created, change
// saying of each whether it returns to the wallet as change.
func createdOutputs(tx *wire.MsgTx, change []bool, params *chaincfg.Params) (
	[]*pb.CreatedOutput, error) {

	if len(change) != len(tx.TxOut) {
		return nil, status.Errorf(codes.Internal,
			"change known for %d of %d outputs", len(change), len(tx.TxOut))
	}
	created := make([]*pb.CreatedOutput, len(tx.TxOut))
	for i, out := range tx.TxOut {
		var address string
		_, addrs, _, err := txscript.ExtractPkScriptAddrs(out.PkScript, params)
		if err == nil && len(addrs) == 1 {
			address, err = encodeAddress(addrs[0], !out.TokenData.IsEmpty())
			if err != nil {
				return nil, err
			}
		}
		created[i] = &pb.CreatedOutput{
			Address: address,
			Amount:  out.Value,
			Token:   marshalTokenData(&out.TokenData),
			Change:  change[i],
		}
	}
	return created, nil
}

func (s *walletServer) SweepAccount(ctx context.Context, req *pb.SweepAccountRequest) (
	*pb.SweepAccountResponse, error) {

	rate, err := feeRate(req.SatPerKbFee)
	if err != nil {
		return nil, err
	}
	addr, err := decodeAddress(req.SweepToAddress, s.wallet.Load().ChainParams())
	if err != nil {
		return nil, err
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"invalid address %q: %v", req.SweepToAddress, err)
	}

	policy := wallet.OutputSelectionPolicy{
		Account:               req.Account,
		RequiredConfirmations: 0,
	}
	unspentOutputs, err := s.wallet.Load().UnspentOutputs(policy)
	if err != nil {
		return nil, translateError(err)
	}

	// The largest coins first, as many as fit in one standard transaction,
	// so that it sends the most it can.  A sweep of every coin, as many as a
	// wallet that took part in many fusions has, was refused by the network
	// as too large.  What's left is said, for the user to send again.
	sort.SliceStable(unspentOutputs, func(i, j int) bool {
		return unspentOutputs[i].Output.Value > unspentOutputs[j].Output.Value
	})
	sweepOut := []*wire.TxOut{wire.NewTxOut(0, script, wire.TokenData{})}
	var totalIn, leftAmount bchutil.Amount
	var leftCount uint32
	var inputs []*wire.TxIn
	var inputValues []int64
	for _, u := range unspentOutputs {
		if leftCount > 0 || txsizes.EstimateSerializeSize(len(inputs)+1,
			sweepOut, false) > txrules.MaxStandardTxSize {

			leftCount++
			leftAmount += bchutil.Amount(u.Output.Value)
			continue
		}
		totalIn += bchutil.Amount(u.Output.Value)
		inputValues = append(inputValues, u.Output.Value)
		inputs = append(inputs, wire.NewTxIn(&u.OutPoint, nil))
	}

	out, fee, err := sweepOutput(script, len(inputs), totalIn, rate)
	if err != nil {
		return nil, err
	}

	tx := &wire.MsgTx{
		Version:  wire.TxVersion,
		TxIn:     inputs,
		TxOut:    []*wire.TxOut{out},
		LockTime: 0,
	}

	var serializedTx bytes.Buffer
	err = tx.BchEncode(&serializedTx, wire.ProtocolVersion, wire.BaseEncoding)
	if err != nil {
		return nil, err
	}

	created, err := createdOutputs(tx, []bool{false},
		s.wallet.Load().ChainParams())
	if err != nil {
		return nil, err
	}

	return &pb.SweepAccountResponse{
		SerializedTransaction: serializedTx.Bytes(),
		InputValues:           inputValues,
		TotalAmount:           out.Value,
		Fee:                   int64(fee),
		LeftCount:             leftCount,
		LeftAmount:            int64(leftAmount),
		Outputs:               created,
	}, nil
}

func marshalGetTransactionsResult(wresp *wallet.GetTransactionsResult) (
	*pb.GetTransactionsResponse, error) {

	resp := &pb.GetTransactionsResponse{
		MinedTransactions:   marshalBlocks(wresp.MinedTransactions),
		UnminedTransactions: marshalTransactionDetails(wresp.UnminedTransactions),
	}
	return resp, nil
}

// BUGS:
// - MinimumRecentTransactions is ignored.
// - Wrong error codes when a block height or hash is not recognized
func (s *walletServer) GetTransactions(ctx context.Context, req *pb.GetTransactionsRequest) (
	resp *pb.GetTransactionsResponse, err error) {

	var startBlock, endBlock *wallet.BlockIdentifier
	if req.StartingBlockHash != nil && req.StartingBlockHeight != 0 {
		return nil, errors.New(
			"starting block hash and height may not be specified simultaneously")
	} else if req.StartingBlockHash != nil {
		startBlockHash, err := chainhash.NewHash(req.StartingBlockHash)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s", err.Error())
		}
		startBlock = wallet.NewBlockIdentifierFromHash(startBlockHash)
	} else if req.StartingBlockHeight != 0 {
		startBlock = wallet.NewBlockIdentifierFromHeight(req.StartingBlockHeight)
	}

	if req.EndingBlockHash != nil && req.EndingBlockHeight != 0 {
		return nil, status.Errorf(codes.InvalidArgument,
			"ending block hash and height may not be specified simultaneously")
	} else if req.EndingBlockHash != nil {
		endBlockHash, err := chainhash.NewHash(req.EndingBlockHash)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s", err.Error())
		}
		endBlock = wallet.NewBlockIdentifierFromHash(endBlockHash)
	} else if req.EndingBlockHeight != 0 {
		endBlock = wallet.NewBlockIdentifierFromHeight(req.EndingBlockHeight)
	}

	var minRecentTxs int
	if req.MinimumRecentTransactions != 0 {
		if endBlock != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"ending block and minimum number of recent transactions "+
					"may not be specified simultaneously")
		}
		minRecentTxs = int(req.MinimumRecentTransactions)
		if minRecentTxs < 0 {
			return nil, status.Errorf(codes.InvalidArgument,
				"minimum number of recent transactions may not be negative")
		}
	}

	_ = minRecentTxs

	get := s.wallet.Load().GetTransactions
	if req.OmitRawTransactions {
		get = s.wallet.Load().GetTransactionsWithoutRaw
	}
	gtr, err := get(startBlock, endBlock, ctx.Done())
	if err != nil {
		return nil, translateError(err)
	}
	return marshalGetTransactionsResult(gtr)
}

func (s *walletServer) ChangePassphrase(ctx context.Context, req *pb.ChangePassphraseRequest) (
	*pb.ChangePassphraseResponse, error) {

	defer func() {
		zero.Bytes(req.OldPassphrase)
		zero.Bytes(req.NewPassphrase)
	}()

	var err error
	switch req.Key {
	case pb.ChangePassphraseRequest_PRIVATE:
		err = s.wallet.Load().ChangePrivatePassphrase(req.OldPassphrase, req.NewPassphrase)
	case pb.ChangePassphraseRequest_PUBLIC:
		err = s.wallet.Load().ChangePublicPassphrase(req.OldPassphrase, req.NewPassphrase)
	default:
		return nil, status.Errorf(codes.InvalidArgument, "Unknown key type (%d)", req.Key)
	}
	if err != nil {
		return nil, translateError(err)
	}
	return &pb.ChangePassphraseResponse{}, nil
}

// BUGS:
// - InputIndexes request field is ignored.
func (s *walletServer) SignTransaction(ctx context.Context, req *pb.SignTransactionRequest) (
	*pb.SignTransactionResponse, error) {
	defer zero.Bytes(req.Passphrase)

	var tx wire.MsgTx
	err := tx.Deserialize(bytes.NewReader(req.SerializedTransaction))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"Bytes do not represent a valid raw transaction: %v", err)
	}

	lock := make(chan time.Time, 1)
	defer func() {
		lock <- time.Time{} // send matters, not the value
	}()
	err = s.wallet.Load().Unlock(req.Passphrase, lock)
	if err != nil {
		return nil, translateError(err)
	}

	invalidSigs, err := s.wallet.Load().SignTransaction(&tx, req.InputValues,
		txscript.SigHashAll, nil, nil, nil, req.AllowTokenBurn)
	if err != nil {
		return nil, translateError(err)
	}

	invalidInputIndexes := make([]uint32, len(invalidSigs))
	for i, e := range invalidSigs {
		invalidInputIndexes[i] = e.InputIndex
	}

	var serializedTransaction bytes.Buffer
	serializedTransaction.Grow(tx.SerializeSize())
	err = tx.Serialize(&serializedTransaction)
	if err != nil {
		return nil, translateError(err)
	}

	resp := &pb.SignTransactionResponse{
		Transaction:          serializedTransaction.Bytes(),
		UnsignedInputIndexes: invalidInputIndexes,
	}
	return resp, nil
}

// BUGS:
//   - The transaction is not inspected to be relevant before publishing using
//     sendrawtransaction, so connection errors to bchd could result in the tx
//     never being added to the wallet database.
//   - Once the above bug is fixed, wallet will require a way to purge invalid
//     transactions from the database when they are rejected by the network, other
//     than double spending them.
func (s *walletServer) PublishTransaction(ctx context.Context, req *pb.PublishTransactionRequest) (
	*pb.PublishTransactionResponse, error) {

	var msgTx wire.MsgTx
	err := msgTx.Deserialize(bytes.NewReader(req.SignedTransaction))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"Bytes do not represent a valid raw transaction: %v", err)
	}

	err = s.wallet.Load().PublishTransaction(&msgTx)
	if err != nil {
		return nil, translateError(err)
	}
	txid := msgTx.TxHash()
	return &pb.PublishTransactionResponse{Hash: txid[:]}, nil
}

func (s *walletServer) Rescan(ctx context.Context, req *pb.RescanRequest) (
	*pb.RescanResponse, error) {

	// Without a chain client, nothing takes the job, and submitting it
	// would wait until the wallet stops.
	if s.wallet.Load().ChainClient() == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"chain client not available yet")
	}

	job, err := s.wallet.Load().NewRescanJob()
	if err != nil {
		return nil, err
	}
	s.wallet.Load().SubmitRescan(job)
	return &pb.RescanResponse{}, nil
}

func (s *walletServer) DownloadPaymentRequest(ctx context.Context, req *pb.DownloadPaymentRequestRequest) (
	*pb.DownloadPaymentRequestResponse, error) {

	client := pymtproto.NewPaymentProtocolClient(s.wallet.Load().ChainParams(), s.wallet.Load().GetProxyDialer())
	pr, err := client.DownloadPaymentRequest(ctx, req.Uri)
	if err != nil {
		return nil, err
	}
	if pr.Protocol == pymtproto.ProtocolJPPv2 {
		s.rememberJPPRequest(pr.PaymentURL, pr.Expires)
	}
	return paymentRequestResponse(pr), nil
}

func (s *walletServer) ParsePaymentRequest(ctx context.Context, req *pb.ParsePaymentRequestRequest) (
	*pb.DownloadPaymentRequestResponse, error) {

	client := pymtproto.NewPaymentProtocolClient(s.wallet.Load().ChainParams(), s.wallet.Load().GetProxyDialer())
	pr, err := client.ParseBip0070PaymentRequest(req.PaymentRequest)
	if err != nil {
		return nil, err
	}
	return paymentRequestResponse(pr), nil
}

// paymentRequestResponse returns the response that describes a checked payment
// request.
func paymentRequestResponse(pr *pymtproto.PaymentRequest) *pb.DownloadPaymentRequestResponse {
	protocol := pb.PaymentProtocol_BIP70
	if pr.Protocol == pymtproto.ProtocolJPPv2 {
		protocol = pb.PaymentProtocol_JSON_PAYMENT_PROTOCOL_V2
	}
	resp := &pb.DownloadPaymentRequestResponse{
		PayToName:           pr.PayToName,
		Expires:             pr.Expires.Unix(),
		Memo:                pr.Memo,
		PaymentUrl:          pr.PaymentURL,
		MerchantData:        pr.MerchantData,
		Protocol:            protocol,
		RequiredSatPerKbFee: uint32(pr.RequiredFeeRate),
	}
	for _, out := range pr.Outputs {
		output := &pb.DownloadPaymentRequestResponse_Output{
			Amount:  int64(out.Amount.ToUnit(bchutil.AmountSatoshi)),
			Address: out.Address.String(),
		}
		resp.Outputs = append(resp.Outputs, output)
	}
	return resp
}

func (s *walletServer) PostPayment(ctx context.Context, req *pb.PostPaymentRequest) (
	*pb.PostPaymentResponse, error) {

	payment := &pymtproto.Payment{
		Protocol:     pymtproto.ProtocolBIP70,
		PaymentURL:   req.PaymentUrl,
		MerchantData: req.MerchantData,
		Memo:         req.Memo,
	}

	// A client that predates the protocol field sends BIP70, its zero value,
	// whatever the request, so the request downloaded for the payment URL
	// decides when it was a JSON Payment Protocol one.
	protocol := req.Protocol
	if protocol == pb.PaymentProtocol_BIP70 && s.isJPPRequest(req.PaymentUrl) {
		protocol = pb.PaymentProtocol_JSON_PAYMENT_PROTOCOL_V2
	}
	switch protocol {
	case pb.PaymentProtocol_BIP70:
		if req.RefundOutput == nil {
			return nil, status.Errorf(codes.InvalidArgument, "no refund output")
		}
		refundAddr, err := decodeAddress(req.RefundOutput.Address, s.wallet.Load().ChainParams())
		if err != nil {
			return nil, err
		}
		payment.RefundOutput = pymtproto.Output{
			Amount:  bchutil.Amount(req.RefundOutput.Amount),
			Address: refundAddr,
		}
	case pb.PaymentProtocol_JSON_PAYMENT_PROTOCOL_V2:
		payment.Protocol = pymtproto.ProtocolJPPv2
	default:
		return nil, status.Errorf(codes.InvalidArgument,
			"unknown payment protocol %v", req.Protocol)
	}

	for _, serializedTx := range req.Transactions {
		tx := &wire.MsgTx{}
		if err := tx.BchDecode(bytes.NewReader(serializedTx), wire.ProtocolVersion, wire.BaseEncoding); err != nil {
			return nil, err
		}
		payment.Transactions = append(payment.Transactions, tx)
	}

	client := pymtproto.NewPaymentProtocolClient(s.wallet.Load().ChainParams(), s.wallet.Load().GetProxyDialer())
	ackMemo, err := client.PostPayment(ctx, payment)
	if err != nil {
		return nil, err
	}

	// The merchant has accepted the payment, so record its transactions,
	// which also broadcasts them as the merchant does.  Otherwise the
	// wallet would spend their inputs again until it sees them on the
	// network.  The payment is made either way, so a failure is only
	// logged.
	for _, tx := range payment.Transactions {
		if err := s.wallet.Load().PublishTransaction(tx); err != nil {
			log.Warnf("Unable to record payment transaction %v: %v",
				tx.TxHash(), err)
		}
	}

	resp := &pb.PostPaymentResponse{
		Memo: ackMemo,
	}
	return resp, nil
}

// rememberJPPRequest remembers, until it expires, that the payment request
// whose payments go to paymentURL uses the JSON Payment Protocol, and forgets
// the requests that have expired.
func (s *walletServer) rememberJPPRequest(paymentURL string, expires time.Time) {
	s.jppMtx.Lock()
	defer s.jppMtx.Unlock()

	now := time.Now()
	for u, exp := range s.jppRequests {
		if !exp.After(now) {
			delete(s.jppRequests, u)
		}
	}
	if s.jppRequests == nil {
		s.jppRequests = make(map[string]time.Time)
	}
	s.jppRequests[paymentURL] = expires
}

// isJPPRequest returns whether DownloadPaymentRequest returned a JSON Payment
// Protocol request, which hasn't expired, whose payments go to paymentURL.
func (s *walletServer) isJPPRequest(paymentURL string) bool {
	s.jppMtx.Lock()
	defer s.jppMtx.Unlock()

	expires, ok := s.jppRequests[paymentURL]
	return ok && expires.After(time.Now())
}

func (s *walletServer) ValidateAddress(ctx context.Context, req *pb.ValidateAddressRequest) (
	*pb.ValidateAddressResponse, error) {

	addr, err := decodeAddress(req.Address, s.wallet.Load().ChainParams())
	if err != nil {
		return &pb.ValidateAddressResponse{}, nil
	}
	t, ok := addr.(bchutil.TokenAwareAddress)
	resp := &pb.ValidateAddressResponse{
		Valid:      true,
		TokenAware: ok && t.IsTokenAware(),
	}
	switch addr.(type) {
	case *bchutil.LegacyAddressPubKeyHash:
		resp.Legacy = true
	case *bchutil.LegacyAddressScriptHash:
		resp.Legacy = true
		resp.ScriptHash = true
	case *bchutil.AddressScriptHash, *bchutil.AddressScriptHash32:
		resp.ScriptHash = true
	}
	return resp, nil
}

func marshalTransactionInputs(v []wallet.TransactionSummaryInput) []*pb.TransactionDetails_Input {
	inputs := make([]*pb.TransactionDetails_Input, len(v))
	for i := range v {
		input := &v[i]
		inputs[i] = &pb.TransactionDetails_Input{
			Index:           input.Index,
			PreviousAccount: input.PreviousAccount,
			PreviousAmount:  int64(input.PreviousAmount),
			PreviousToken:   marshalTokenData(&input.PreviousToken),
		}
	}
	return inputs
}

func marshalTransactionOutputs(v []wallet.TransactionSummaryOutput) []*pb.TransactionDetails_Output {
	outputs := make([]*pb.TransactionDetails_Output, len(v))
	for i := range v {
		output := &v[i]
		var address string
		if output.Address != nil {
			address = output.Address.String()
		}
		outputs[i] = &pb.TransactionDetails_Output{
			Index:    output.Index,
			Account:  output.Account,
			Internal: output.Internal,
			Address:  address,
			Amount:   int64(output.Amount.ToUnit(bchutil.AmountSatoshi)),
			Token:    marshalTokenData(&output.Token),
		}
	}
	return outputs
}

func marshalOtherOutputs(v []wallet.TransactionSummaryOtherOutput) []*pb.TransactionDetails_OtherOutput {
	outputs := make([]*pb.TransactionDetails_OtherOutput, len(v))
	for i := range v {
		output := &v[i]
		var address string
		if output.Address != nil {
			address = output.Address.String()
		}
		outputs[i] = &pb.TransactionDetails_OtherOutput{
			Index:    output.Index,
			Address:  address,
			Amount:   int64(output.Amount.ToUnit(bchutil.AmountSatoshi)),
			Token:    marshalTokenData(&output.Token),
			OpReturn: output.OpReturn,
		}
	}
	return outputs
}

// marshalTokenData returns the tokens an output carries, or nil if it carries
// none.  The category is in the byte order of transaction IDs.
func marshalTokenData(token *wire.TokenData) *pb.TokenData {
	if token.IsEmpty() {
		return nil
	}
	tokenData := &pb.TokenData{
		Category:   chainhash.Hash(token.CategoryID).String(),
		HasNft:     token.HasNFT(),
		Capability: marshalCapability(token.GetCapability()),
		Commitment: token.Commitment,
	}
	if token.HasAmount() {
		tokenData.Amount = token.Amount
	}
	return tokenData
}

// marshalTokenBalances returns the token balances with their categories in the
// byte order of transaction IDs.
func marshalTokenBalances(v []wallet.TokenBalance) []*pb.TokenBalancesResponse_Balance {
	balances := make([]*pb.TokenBalancesResponse_Balance, len(v))
	for i := range v {
		bal := &v[i]
		nfts := make([]*pb.TokenBalancesResponse_NFT, len(bal.NFTs))
		for j := range bal.NFTs {
			nft := &bal.NFTs[j]
			nfts[j] = &pb.TokenBalancesResponse_NFT{
				TransactionHash: nft.OutPoint.Hash[:],
				OutputIndex:     nft.OutPoint.Index,
				Capability:      marshalCapability(nft.Capability),
				Commitment:      nft.Commitment,
			}
		}
		outputs := make([]*pb.TokenBalancesResponse_Output, len(bal.Outputs))
		for j := range bal.Outputs {
			out := &bal.Outputs[j]
			outputs[j] = &pb.TokenBalancesResponse_Output{
				TransactionHash: out.OutPoint.Hash[:],
				OutputIndex:     out.OutPoint.Index,
				Satoshis:        int64(out.Amount),
				Token:           marshalTokenData(&out.Token),
			}
		}
		balances[i] = &pb.TokenBalancesResponse_Balance{
			Category: bal.Category.String(),
			Amount:   bal.Amount,
			Nfts:     nfts,
			Outputs:  outputs,
		}
	}
	return balances
}

// marshalCapability returns the capability of an NFT.
func marshalCapability(capability byte) pb.TokenData_Capability {
	switch capability {
	case wire.MUTABLE:
		return pb.TokenData_MUTABLE
	case wire.MINTING:
		return pb.TokenData_MINTING
	default:
		return pb.TokenData_NONE
	}
}

func marshalTransactionDetails(v []wallet.TransactionSummary) []*pb.TransactionDetails {
	txs := make([]*pb.TransactionDetails, len(v))
	for i := range v {
		tx := &v[i]
		txs[i] = &pb.TransactionDetails{
			Hash:         tx.Hash[:],
			Transaction:  tx.Transaction,
			Debits:       marshalTransactionInputs(tx.MyInputs),
			Credits:      marshalTransactionOutputs(tx.MyOutputs),
			Fee:          int64(tx.Fee),
			Timestamp:    tx.Timestamp,
			OtherOutputs: marshalOtherOutputs(tx.OtherOutputs),
			InputCount:   tx.InputCount,
		}
	}
	return txs
}

func marshalBlocks(v []wallet.Block) []*pb.BlockDetails {
	blocks := make([]*pb.BlockDetails, len(v))
	for i := range v {
		block := &v[i]
		blocks[i] = &pb.BlockDetails{
			Hash:         block.Hash[:],
			Height:       block.Height,
			Timestamp:    block.Timestamp,
			Transactions: marshalTransactionDetails(block.Transactions),
		}
	}
	return blocks
}

func marshalHashes(v []*chainhash.Hash) [][]byte {
	hashes := make([][]byte, len(v))
	for i, hash := range v {
		hashes[i] = hash[:]
	}
	return hashes
}

//lint:ignore U1000 retained for future account-balance RPC marshaling.
func marshalAccountBalances(v []wallet.AccountBalance) []*pb.AccountBalance {
	balances := make([]*pb.AccountBalance, len(v))
	for i := range v {
		balance := &v[i]
		balances[i] = &pb.AccountBalance{
			Account:      balance.Account,
			TotalBalance: int64(balance.TotalBalance),
		}
	}
	return balances
}

func (s *walletServer) TransactionNotifications(req *pb.TransactionNotificationsRequest,
	svr pb.WalletService_TransactionNotificationsServer) error {

	n := s.wallet.Load().NtfnServer.TransactionNotifications()
	defer n.Done()

	ctxDone := svr.Context().Done()
	for {
		select {
		case v := <-n.C:
			resp := pb.TransactionNotificationsResponse{
				AttachedBlocks:           marshalBlocks(v.AttachedBlocks),
				DetachedBlocks:           marshalHashes(v.DetachedBlocks),
				UnminedTransactions:      marshalTransactionDetails(v.UnminedTransactions),
				UnminedTransactionHashes: marshalHashes(v.UnminedTransactionHashes),
			}
			err := svr.Send(&resp)
			if err != nil {
				return translateError(err)
			}

		case <-ctxDone:
			return nil
		}
	}
}

func (s *walletServer) SpentnessNotifications(req *pb.SpentnessNotificationsRequest,
	svr pb.WalletService_SpentnessNotificationsServer) error {

	if req.NoNotifyUnspent && req.NoNotifySpent {
		return status.Errorf(codes.InvalidArgument,
			"no_notify_unspent and no_notify_spent may not both be true")
	}

	n := s.wallet.Load().NtfnServer.AccountSpentnessNotifications(req.Account)
	defer n.Done()

	ctxDone := svr.Context().Done()
	for {
		select {
		case v := <-n.C:
			spenderHash, spenderIndex, spent := v.Spender()
			if (spent && req.NoNotifySpent) || (!spent && req.NoNotifyUnspent) {
				continue
			}
			index := v.Index()
			resp := pb.SpentnessNotificationsResponse{
				TransactionHash: v.Hash()[:],
				OutputIndex:     index,
			}
			if spent {
				resp.Spender = &pb.SpentnessNotificationsResponse_Spender{
					TransactionHash: spenderHash[:],
					InputIndex:      spenderIndex,
				}
			}
			err := svr.Send(&resp)
			if err != nil {
				return translateError(err)
			}

		case <-ctxDone:
			return nil
		}
	}
}

func (s *walletServer) AccountNotifications(req *pb.AccountNotificationsRequest,
	svr pb.WalletService_AccountNotificationsServer) error {

	n := s.wallet.Load().NtfnServer.AccountNotifications()
	defer n.Done()

	ctxDone := svr.Context().Done()
	for {
		select {
		case v := <-n.C:
			resp := pb.AccountNotificationsResponse{
				AccountNumber:    v.AccountNumber,
				AccountName:      v.AccountName,
				ExternalKeyCount: v.ExternalKeyCount,
				InternalKeyCount: v.InternalKeyCount,
				ImportedKeyCount: v.ImportedKeyCount,
			}
			err := svr.Send(&resp)
			if err != nil {
				return translateError(err)
			}

		case <-ctxDone:
			return nil
		}
	}
}

func (s *walletServer) RescanNotifications(req *pb.RescanNotificationsRequest,
	svr pb.WalletService_RescanNotificationsServer) error {

	n := s.wallet.Load().NtfnServer.RescanNotifications()
	defer n.Done()

	ctxDone := svr.Context().Done()
	for {
		select {
		case v := <-n.C:
			resp := pb.RescanNotificationsResponse{
				Hash:     v.Hash[:],
				Height:   v.Height,
				Finished: v.Finished,
			}
			err := svr.Send(&resp)
			if err != nil {
				return translateError(err)
			}

		case <-ctxDone:
			return nil
		}
	}
}

// StartWalletLoaderService makes the WalletLoaderService of server load wallets
// with loader for activeNet, and marks it ready.  It must be called once for a
// server.
func StartWalletLoaderService(server *grpc.Server, loader *wallet.Loader, activeNet *netparams.Params) {
	svcs := servicesOf(server)
	if svcs == nil {
		return
	}
	svcs.loader.loader = loader
	svcs.loader.activeNet = activeNet
	atomic.StoreUint32(&svcs.loader.ready, 1)
}

func (s *loaderServer) checkReady() bool {
	return atomic.LoadUint32(&s.ready) != 0
}

func (s *loaderServer) CreateWallet(ctx context.Context, req *pb.CreateWalletRequest) (
	*pb.CreateWalletResponse, error) {

	seed, err := helpers.SeedFromMnemonic(req.MnemonicSeed)

	defer func() {
		zero.Bytes(req.PrivatePassphrase)
		zero.Bytes(seed)
		req.WalletBirthday = 0
		req.MnemonicSeed = ""
	}()

	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}

	// Use an insecure public passphrase when the request's is empty.
	pubPassphrase := req.PublicPassphrase
	if len(pubPassphrase) == 0 {
		pubPassphrase = []byte(wallet.InsecurePubPassphrase)
	}

	wallet, err := s.loader.CreateNewWallet(
		pubPassphrase, req.PrivatePassphrase, seed, time.Unix(req.WalletBirthday, 0),
	)
	if err != nil {
		return nil, translateError(err)
	}

	s.mu.Lock()
	if s.rpcClient != nil {
		wallet.SynchronizeRPC(s.rpcClient)
	}
	s.mu.Unlock()

	return &pb.CreateWalletResponse{}, nil
}

func (s *loaderServer) OpenWallet(ctx context.Context, req *pb.OpenWalletRequest) (
	*pb.OpenWalletResponse, error) {

	// Use an insecure public passphrase when the request's is empty.
	pubPassphrase := req.PublicPassphrase
	if len(pubPassphrase) == 0 {
		pubPassphrase = []byte(wallet.InsecurePubPassphrase)
	}

	wallet, err := s.loader.OpenExistingWallet(pubPassphrase, false)
	if err != nil {
		return nil, translateError(err)
	}

	s.mu.Lock()
	if s.rpcClient != nil {
		wallet.SynchronizeRPC(s.rpcClient)
	}
	s.mu.Unlock()

	return &pb.OpenWalletResponse{}, nil
}

func (s *loaderServer) WalletExists(ctx context.Context, req *pb.WalletExistsRequest) (
	*pb.WalletExistsResponse, error) {

	exists, err := s.loader.WalletExists()
	if err != nil {
		return nil, translateError(err)
	}
	return &pb.WalletExistsResponse{Exists: exists}, nil
}

func (s *loaderServer) CloseWallet(ctx context.Context, req *pb.CloseWalletRequest) (
	*pb.CloseWalletResponse, error) {

	err := s.loader.UnloadWallet()
	if err == wallet.ErrNotLoaded {
		return nil, status.Errorf(codes.FailedPrecondition, "wallet is not loaded")
	}
	if err != nil {
		return nil, translateError(err)
	}

	return &pb.CloseWalletResponse{}, nil
}

func (s *loaderServer) StartConsensusRPC(ctx context.Context, req *pb.StartConsensusRpcRequest) (
	*pb.StartConsensusRpcResponse, error) {

	defer zero.Bytes(req.Password)

	defer s.mu.Unlock()
	s.mu.Lock()

	if s.rpcClient != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "RPC client already created")
	}

	networkAddress, err := cfgutil.NormalizeAddress(req.NetworkAddress,
		s.activeNet.RPCClientPort)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"Network address is ill-formed: %v", err)
	}

	// Error if the wallet is already syncing with the network.
	wallet, walletLoaded := s.loader.LoadedWallet()
	if walletLoaded && wallet.SynchronizingToNetwork() {
		return nil, status.Errorf(codes.FailedPrecondition,
			"wallet is loaded and already synchronizing")
	}

	rpcClient, err := chain.NewRPCClient(s.activeNet.Params, networkAddress, req.Username,
		string(req.Password), req.Certificate, len(req.Certificate) == 0, 1)
	if err != nil {
		return nil, translateError(err)
	}

	err = rpcClient.Start()
	if err != nil {
		// Stop the client, which otherwise reconnects on its own when
		// Start connected and then disconnected it, as for another
		// network.
		rpcClient.Stop()
		rpcClient.WaitForShutdown()

		if err == rpcclient.ErrInvalidAuth {
			return nil, status.Errorf(codes.InvalidArgument,
				"Invalid RPC credentials: %v", err)
		}
		return nil, status.Errorf(codes.NotFound,
			"Connection to RPC server failed: %v", err)
	}

	s.rpcClient = rpcClient

	if walletLoaded {
		wallet.SynchronizeRPC(rpcClient)
	}

	return &pb.StartConsensusRpcResponse{}, nil
}

func (s *loaderServer) GenerateMnemonicSeed(ctx context.Context, req *pb.GenerateMnemonicSeedRequest) (
	*pb.GenerateMnemonicSeedResponse, error) {

	ent, err := bip39.NewEntropy(int(req.BitSize))
	if err != nil {
		return nil, err
	}
	mnemonic, err := bip39.NewMnemonic(ent)
	if err != nil {
		return nil, err
	}
	return &pb.GenerateMnemonicSeedResponse{Mnemonic: mnemonic}, nil
}
