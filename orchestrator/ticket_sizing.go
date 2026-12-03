package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/livepeer/node/pm"
)

// TicketSizing limits the exposure of ticket parameters quoted by the orchestrator.
type TicketSizing struct {
	pm.PayerPolicy
	MeteredTicketSeconds int64
}

func (s TicketSizing) validate() error {
	if s.MeteredTicketSeconds < 1 {
		return errors.New("metered ticket duration must be positive")
	}
	return s.PayerPolicy.Validate()
}

func NewAdaptivePaymentEngine(store *RedeemerDB, chain pm.PaymentChain, recipient common.Address, baseline *big.Int, sizing TicketSizing) (*PaymentEngine, error) {
	if err := sizing.validate(); err != nil {
		return nil, err
	}
	engine, err := newPaymentEngine(store, chain, recipient, baseline)
	if err != nil {
		return nil, err
	}
	sizing.MaxTicketEV = new(big.Rat).Set(sizing.MaxTicketEV)
	sizing.MaxBatchEV = new(big.Rat).Set(sizing.MaxBatchEV)
	engine.sizing = &sizing
	return engine, nil
}

var errQuoteUnpayable = errors.New("quote cannot be paid within ticket EV and funding limits")

func (e *PaymentEngine) quoteTicket(ctx context.Context, payer common.Address, price int64, unit string) (pm.ChainSnapshot, *big.Int, *big.Int, error) {
	if e.sizing == nil {
		snapshot, err := e.chain.Snapshot(ctx)
		return snapshot, e.faceValue, e.winProb, err
	}
	funds, err := e.chain.PayerFunds(ctx, payer, e.recipient)
	if err != nil {
		return pm.ChainSnapshot{}, nil, nil, err
	}
	if err := pm.ValidatePayerFunds(funds); err != nil {
		return pm.ChainSnapshot{}, nil, nil, fmt.Errorf("%w: %v", pm.ErrPayerUnavailable, err)
	}
	pending, err := e.store.RecipientLiability(ctx, payer, e.recipient)
	if err != nil {
		return pm.ChainSnapshot{}, nil, nil, err
	}
	reserve := new(big.Int).Sub(funds.Reserve, pending)
	if reserve.Sign() <= 0 {
		return pm.ChainSnapshot{}, nil, nil, pm.ErrPayerUnavailable
	}
	deposit := new(big.Int).Quo(funds.Deposit, big.NewInt(e.sizing.DepositMultiplier))
	if deposit.Sign() <= 0 {
		return pm.ChainSnapshot{}, nil, nil, pm.ErrPayerUnavailable
	}
	now := time.Now()
	desiredFace := e.faceValue
	var gasTarget *big.Int
	if estimate := e.redemptionFee.Load(); estimate != nil && now.Before(estimate.ExpiresAt) {
		gasTarget = new(big.Int).Mul(estimate.Wei, big.NewInt(200))
		if gasTarget.Cmp(desiredFace) > 0 {
			desiredFace = minBigInt(gasTarget, maxWinProb)
		}
	}
	face, odds, err := e.sizing.ticketTerms(minBigInt(desiredFace, deposit), reserve, price, unit)
	if err == nil && gasTarget != nil && face.Cmp(gasTarget) < 0 {
		e.metrics.Add("payment_gas_target_unmet_total", 1, nil)
		if last := e.gasWarningAt.Load(); e.store.logger != nil && now.Unix()-last >= 60 && e.gasWarningAt.CompareAndSwap(last, now.Unix()) {
			e.store.logger.Warn("payment face value below redemption gas target", "event", "payment_challenge", "face_value", face, "target_face_value", gasTarget)
		}
	}
	return funds.Snapshot, face, odds, err
}

func minBigInt(a, b *big.Int) *big.Int {
	if a.Cmp(b) <= 0 {
		return a
	}
	return b
}

func (s TicketSizing) ticketTerms(faceLimit, reserve *big.Int, price int64, unit string) (*big.Int, *big.Int, error) {
	metered := unit == "seconds"
	fee := big.NewRat(price, 1)
	var meteredEV *big.Rat
	if metered {
		meteredEV = new(big.Rat).Mul(fee, big.NewRat(s.MeteredTicketSeconds, 1))
		fee.Mul(fee, big.NewRat(pm.InitialLivePaymentSeconds, 1))
	}
	if fee.Cmp(s.MaxBatchEV) > 0 {
		return nil, nil, errQuoteUnpayable
	}
	maxValidOdds := new(big.Int).Sub(maxWinProb, big.NewInt(1))
	for count := int64(1); count <= pm.MaxTicketBatchSize; count++ {
		// Every ticket in the quoted batch may win.
		face := minBigInt(faceLimit, new(big.Int).Quo(reserve, big.NewInt(count)))
		if face.Sign() == 0 {
			break
		}
		maxOdds := minBigInt(ticketProbability(s.MaxTicketEV, face, big.Floor), maxValidOdds)
		if metered {
			maxOdds = minBigInt(maxOdds, ticketProbability(meteredEV, face, big.Ceil))
		}
		tickets := big.NewRat(count, 1)
		minOdds := ticketProbability(new(big.Rat).Quo(fee, tickets), face, big.Ceil)
		if minOdds.Cmp(maxOdds) > 0 {
			continue
		}
		batchOdds := ticketProbability(new(big.Rat).Quo(s.MaxBatchEV, tickets), face, big.Floor)
		if minOdds.Cmp(batchOdds) <= 0 {
			if metered {
				// Aim for the cadence EV, with enough room for the signer to open
				// the session without exceeding its batch limit.
				return face, minBigInt(maxOdds, batchOdds), nil
			}
			return face, minOdds, nil
		}
	}
	return nil, nil, errQuoteUnpayable
}

func ticketProbability(ev *big.Rat, face *big.Int, rounding big.RoundingMode) *big.Int {
	scaled := new(big.Int).Mul(ev.Num(), maxWinProb)
	denominator := new(big.Int).Mul(ev.Denom(), face)
	odds, _ := new(big.Int).Divide(scaled, denominator, nil, rounding)
	return odds
}
