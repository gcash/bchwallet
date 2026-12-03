// Copyright (c) 2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

// Package txrules provides transaction rules that should be followed by
// transaction authors for wide mempool acceptance and quick mining.
package txrules

import (
	"errors"

	"github.com/gcash/bchd/txscript"
	"github.com/gcash/bchd/wire"
	"github.com/gcash/bchutil"
)

// DefaultRelayFeePerKb is the default minimum relay fee policy for a mempool.
const DefaultRelayFeePerKb bchutil.Amount = 1e3

// MaxStandardTxSize is the largest transaction, in bytes, that nodes relay and
// mine by their standard policy, as bchd's mempool and BCHN have it.  A larger
// one is refused, so a transaction the wallet builds is to fit within it.
const MaxStandardTxSize = 100000

// GetDustThreshold is used to define the amount below which output will be
// determined as dust. Threshold is determined as 3 times the relay fee.
func GetDustThreshold(scriptSize int, relayFeePerKb bchutil.Amount) bchutil.Amount {
	// Calculate the total (estimated) cost to the network.  This is
	// calculated using the serialize size of the output plus the serial
	// size of a transaction input which redeems it.  The output is assumed
	// to be compressed P2PKH as this is the most common script type.  Use
	// the average size of a compressed P2PKH redeem input (148) rather than
	// the largest possible (txsizes.RedeemP2PKHInputSize).
	totalSize := 8 + wire.VarIntSerializeSize(uint64(scriptSize)) +
		scriptSize + 148
	return dustThreshold(totalSize, relayFeePerKb)
}

// OutputDustThreshold is GetDustThreshold for output, counting all of its
// serialized size, its tokens included, as bchd does.
func OutputDustThreshold(output *wire.TxOut, relayFeePerKb bchutil.Amount) bchutil.Amount {
	return dustThreshold(output.SerializeSize()+148, relayFeePerKb)
}

// TokenOutputFloor is the least BCH the wallet puts on an output with tokens
// when it isn't asked for an amount, as mainnet-js wallets attach and other
// wallets expect, so that a token sent or kept as change carries enough to be
// moved again without first adding BCH for its dust limit.
const TokenOutputFloor bchutil.Amount = 1000

// TokenOutputValue is the BCH the wallet puts on output, which holds tokens,
// when it isn't asked for an amount: TokenOutputFloor, or the output's dust
// threshold where that's higher, as it is for a large NFT commitment.
func TokenOutputValue(output *wire.TxOut, relayFeePerKb bchutil.Amount) bchutil.Amount {
	return max(TokenOutputFloor, OutputDustThreshold(output, relayFeePerKb))
}

// dustThreshold returns the dust threshold of an output whose serialized size,
// plus that of an input that redeems it, is totalSize.
func dustThreshold(totalSize int, relayFeePerKb bchutil.Amount) bchutil.Amount {
	byteFee := relayFeePerKb / 1000
	relayFee := bchutil.Amount(totalSize) * byteFee
	return 3 * relayFee
}

// IsDustAmount determines whether a transaction output value and script length would
// cause the output to be considered dust.  Transactions with dust outputs are
// not standard and are rejected by mempools with default policies.
func IsDustAmount(amount bchutil.Amount, scriptSize int, relayFeePerKb bchutil.Amount) bool {
	return amount < GetDustThreshold(scriptSize, relayFeePerKb)
}

// IsDustOutput determines whether a transaction output is considered dust.
// Transactions with dust outputs are not standard and are rejected by mempools
// with default policies.
func IsDustOutput(output *wire.TxOut, relayFeePerKb bchutil.Amount) bool {
	// Unspendable outputs which solely carry data are not checked for dust.
	if txscript.GetScriptClass(output.PkScript) == txscript.NullDataTy {
		return false
	}

	// All other unspendable outputs are considered dust.
	if txscript.IsUnspendable(output.PkScript) {
		return true
	}

	return bchutil.Amount(output.Value) <
		OutputDustThreshold(output, relayFeePerKb)
}

// Transaction rule violations
var (
	ErrAmountNegative   = errors.New("transaction output amount is negative")
	ErrAmountExceedsMax = errors.New("transaction output amount exceeds maximum value")
	ErrOutputIsDust     = errors.New("transaction output is dust")
)

// CheckOutput performs simple consensus and policy tests on a transaction
// output.
func CheckOutput(output *wire.TxOut, relayFeePerKb bchutil.Amount) error {
	if output.Value < 0 {
		return ErrAmountNegative
	}
	if output.Value > bchutil.MaxSatoshi {
		return ErrAmountExceedsMax
	}
	if IsDustOutput(output, relayFeePerKb) {
		return ErrOutputIsDust
	}
	return nil
}

// FeeForSerializeSize calculates the required fee for a transaction of some
// arbitrary size given a mempool's relay fee policy.
func FeeForSerializeSize(relayFeePerKb bchutil.Amount, txSerializeSize int) bchutil.Amount {
	fee := relayFeePerKb * bchutil.Amount(txSerializeSize) / 1000

	if fee == 0 && relayFeePerKb > 0 {
		fee = relayFeePerKb
	}

	if fee < 0 || fee > bchutil.MaxSatoshi {
		fee = bchutil.MaxSatoshi
	}

	return fee
}
