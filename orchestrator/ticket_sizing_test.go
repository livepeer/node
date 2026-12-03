package orchestrator

import (
	"context"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/livepeer/node/pm"
	"github.com/livepeer/node/redemption"
	"github.com/stretchr/testify/require"
)

func TestAdaptiveFaceValue(t *testing.T) {
	store, err := OpenRedeemerDB(filepath.Join(t.TempDir(), "tickets.sqlite"))
	require.NoError(t, err)
	defer store.Close()
	chain := &recipientTestChain{active: true, block: 50}
	engine, err := NewAdaptivePaymentEngine(store, chain, common.HexToAddress("0x1234"), big.NewInt(1000), TicketSizing{PayerPolicy: pm.DefaultPayerPolicy(), MeteredTicketSeconds: 3})
	require.NoError(t, err)
	now := time.Now()
	chain.funds = func(_ context.Context, funds pm.PayerFunds) (pm.PayerFunds, error) {
		funds.Deposit, funds.Reserve = big.NewInt(6000), big.NewInt(5000)
		return funds, nil
	}
	face := func() int64 {
		_, face, _, err := engine.quoteTicket(t.Context(), common.HexToAddress("0x5678"), 10, "fixed")
		require.NoError(t, err)
		return face.Int64()
	}
	require.EqualValues(t, 1000, face())
	engine.redemptionFee.Store(&redemption.FeeEstimate{Wei: big.NewInt(30), ExpiresAt: now.Add(time.Minute)})
	require.EqualValues(t, 5000, face())
	engine.redemptionFee.Store(&redemption.FeeEstimate{Wei: big.NewInt(30), ExpiresAt: now})
	require.EqualValues(t, 1000, face())
}

func TestQuotedBatchFitsAvailableReserve(t *testing.T) {
	sizing := TicketSizing{PayerPolicy: pm.PayerPolicy{
		MaxTicketEV: big.NewRat(30_000_000_000_000, 1), MaxBatchEV: big.NewRat(3_000_000_000_000_000, 1), DepositMultiplier: 1,
	}, MeteredTicketSeconds: 3}
	reserve := big.NewInt(526_552_682_532_519)
	for _, tt := range []struct {
		unit              string
		price, openingFee int64
		tickets           int
	}{
		{"fixed", 201_300_000_000_000, 201_300_000_000_000, 7},
		{"seconds", 10_000_000_000, 10_000_000_000 * pm.InitialLivePaymentSeconds, 4},
	} {
		t.Run(tt.unit, func(t *testing.T) {
			face, odds, err := sizing.ticketTerms(big.NewInt(1_053_105_365_065_039), reserve, tt.price, tt.unit)
			require.NoError(t, err)
			count, err := pm.RemoteBatchSize(pm.TicketParams{FaceValue: face, WinProb: odds}, big.NewRat(tt.openingFee, 1), new(big.Rat))
			require.NoError(t, err)
			require.Equal(t, tt.tickets, count)
			require.Equal(t, new(big.Int).Quo(reserve, big.NewInt(int64(count))), face)
		})
	}
}

func TestMeteredOpeningFitsBatchLimit(t *testing.T) {
	sizing := TicketSizing{PayerPolicy: pm.DefaultPayerPolicy(), MeteredTicketSeconds: 3}
	const rate = 1_800_000_000_000
	limit := big.NewInt(1_053_105_365_065_039)
	reserve := new(big.Int).Mul(limit, big.NewInt(pm.MaxTicketBatchSize))
	face, odds, err := sizing.ticketTerms(limit, reserve, rate, "seconds")
	require.NoError(t, err)
	params := pm.TicketParams{FaceValue: face, WinProb: odds}
	count, err := pm.RemoteBatchSize(params, big.NewRat(rate*pm.InitialLivePaymentSeconds, 1), new(big.Rat))
	require.NoError(t, err)
	require.Equal(t, 7, count)
	ev := new(big.Rat).SetFrac(new(big.Int).Mul(face, odds), maxWinProb)
	require.LessOrEqual(t, new(big.Rat).Mul(ev, big.NewRat(int64(count), 1)).Cmp(sizing.MaxBatchEV), 0)
	_, _, err = sizing.ticketTerms(limit, reserve, 2_000_000_000_001, "seconds")
	require.ErrorIs(t, err, errQuoteUnpayable)
}
