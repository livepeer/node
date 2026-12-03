package redemption

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

type timedFeeReceipt func(context.Context, common.Hash) (*types.Receipt, time.Time, error)

func (f timedFeeReceipt) FinalizedReceiptWithTime(ctx context.Context, hash common.Hash) (*types.Receipt, time.Time, error) {
	return f(ctx, hash)
}

func TestRedemptionFeeEstimate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fees.sqlite")
	store, err := OpenRedeemerDB(path)
	require.NoError(t, err)
	get := func(handler http.Handler) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/fee-estimate", nil))
		return response
	}
	now := time.Now().Truncate(time.Second)
	older := now.Add(-feeWindow + 2*time.Minute)
	empty := Handler(store)
	require.Equal(t, http.StatusNoContent, get(empty).Code)
	for i := int64(1); i <= 20; i++ {
		hash := common.BigToHash(big.NewInt(i))
		receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, GasUsed: 100, EffectiveGasPrice: big.NewInt(i)}
		minedAt := now
		if i == 1 {
			minedAt = older
		}
		require.NoError(t, store.recordFee(t.Context(), hash, receipt, minedAt))
		require.NoError(t, store.recordFee(t.Context(), hash, receipt, now))
	}
	require.Equal(t, http.StatusNoContent, get(empty).Code)
	require.NoError(t, store.recordFee(t.Context(), common.Hash{2}, &types.Receipt{
		Status: types.ReceiptStatusSuccessful, GasUsed: 100, EffectiveGasPrice: big.NewInt(1),
	}, older.Add(-time.Minute)))
	require.NoError(t, store.recordFee(t.Context(), common.Hash{1}, &types.Receipt{GasUsed: 10_000, EffectiveGasPrice: big.NewInt(500)}, now))
	require.NoError(t, store.Close())
	store, err = OpenRedeemerDB(path)
	require.NoError(t, err)
	defer store.Close()
	handler := Handler(store)
	client, disconnect := context.WithCancel(t.Context())
	disconnect()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequestWithContext(client, http.MethodGet, "/fee-estimate", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var estimate feeEstimateResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &estimate))
	require.Equal(t, "1900", estimate.Wei)
	require.True(t, estimate.ExpiresAt.Equal(older.Add(feeWindow)))
	_, err = store.db.ExecContext(t.Context(), "UPDATE redemption_fee_samples SET block_time=?", now.Add(-feeWindow).Unix())
	require.NoError(t, err)
	require.Equal(t, response.Body.String(), get(handler).Body.String())
	require.Equal(t, http.StatusNoContent, get(Handler(store)).Code)
}

func TestFeeReceiptRemainsEligibleAfterFinalizedUse(t *testing.T) {
	f := newRecoveryRPC(t)
	store, ticket := f.store(t, 9)
	chain := f.Chain(t)
	prepared, err := chain.PrepareRedemption(t.Context(), recoveryKey(t), big.NewInt(1), redeemTicket(ticket))
	require.NoError(t, err)
	require.NoError(t, store.RecordPrepared(t.Context(), ticket, prepared))
	finalized, err := chain.RedemptionSnapshot(t.Context(), "finalized")
	require.NoError(t, err)
	require.NoError(t, store.settle(t.Context(), ticket, "used", finalized))
	_, err = store.db.Exec("UPDATE redemption_fee_samples SET block_time=?", time.Now().Add(-time.Hour).Unix())
	require.NoError(t, err)
	expired := common.Hash{1}
	_, err = store.db.Exec("INSERT INTO redemption_fee_samples(hash,block_time) VALUES(?,?)", expired.Hex(), time.Now().Add(-feeWindow).Unix())
	require.NoError(t, err)
	rpcErr := errors.New("receipt RPC unavailable")
	require.ErrorIs(t, store.collectUsedFees(t.Context(), timedFeeReceipt(func(context.Context, common.Hash) (*types.Receipt, time.Time, error) {
		return nil, time.Time{}, rpcErr
	})), rpcErr)
	count, err := store.WinningTicketCount(ticket.PayerAddress)
	require.NoError(t, err)
	require.Zero(t, count)
	var nextAttempt int64
	require.NoError(t, store.db.QueryRow("SELECT next_attempt FROM redemption_fee_samples WHERE hash=?", prepared.Hash.Hex()).Scan(&nextAttempt))
	require.Greater(t, nextAttempt, time.Now().Add(5*time.Minute).Unix())
	require.NoError(t, store.db.QueryRow("SELECT count(*) FROM redemption_fee_samples WHERE hash=?", expired.Hex()).Scan(&count))
	require.Zero(t, count)

	_, err = store.db.Exec("UPDATE redemption_fee_samples SET next_attempt=0")
	require.NoError(t, err)
	minedAt := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, store.collectUsedFees(t.Context(), timedFeeReceipt(func(_ context.Context, hash common.Hash) (*types.Receipt, time.Time, error) {
		require.Equal(t, prepared.Hash, hash)
		return &types.Receipt{Status: types.ReceiptStatusSuccessful, GasUsed: 100, EffectiveGasPrice: big.NewInt(4)}, minedAt, nil
	})))
	var fee []byte
	var blockTime int64
	require.NoError(t, store.db.QueryRow("SELECT fee,block_time FROM redemption_fee_samples WHERE hash=?", prepared.Hash.Hex()).Scan(&fee, &blockTime))
	require.Equal(t, int64(400), new(big.Int).SetBytes(fee).Int64())
	require.Equal(t, minedAt.Unix(), blockTime)
}

func TestFeeWriteFailureDoesNotBlockReceiptSettlement(t *testing.T) {
	for _, phase := range []string{"confirmed", "used"} {
		t.Run(phase, func(t *testing.T) {
			f := newRecoveryRPC(t)
			store, ticket := f.store(t, 9)
			chain := f.Chain(t)
			prepared, err := chain.PrepareRedemption(t.Context(), recoveryKey(t), big.NewInt(1), redeemTicket(ticket))
			require.NoError(t, err)
			require.NoError(t, store.RecordPrepared(t.Context(), ticket, prepared))
			finalized, err := chain.RedemptionSnapshot(t.Context(), "finalized")
			require.NoError(t, err)
			_, err = store.db.Exec(`CREATE TRIGGER disable_fee_writes BEFORE INSERT ON redemption_fee_samples
 BEGIN SELECT RAISE(ABORT, 'test fee write failure'); END`)
			require.NoError(t, err)
			if phase == "used" {
				require.NoError(t, store.settle(t.Context(), ticket, phase, finalized))
			} else {
				receipt := &types.Receipt{
					Status: types.ReceiptStatusSuccessful, BlockNumber: finalized.Number, BlockHash: finalized.BlockHash,
					GasUsed: 100, EffectiveGasPrice: big.NewInt(4),
				}
				require.NoError(t, store.confirmReceipt(t.Context(), ticket.Sig, prepared.Hash, receipt, time.Now()))
			}
			count, err := store.WinningTicketCount(ticket.PayerAddress)
			require.NoError(t, err)
			require.Zero(t, count)
			var settledPhase string
			require.NoError(t, store.db.QueryRow("SELECT phase FROM redemption_attempts WHERE sig=?", ticket.Sig).Scan(&settledPhase))
			require.Equal(t, phase, settledPhase)
		})
	}
}
