package redemption

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	feeWindow     = 24 * time.Hour
	maxFeeSamples = 2048
	minFeeSamples = 20
)

func (s *RedeemerDB) recordFee(ctx context.Context, hash common.Hash, receipt *types.Receipt, minedAt time.Time) error {
	cutoff := time.Now().Add(-feeWindow)
	if receipt.Status != types.ReceiptStatusSuccessful || receipt.GasUsed == 0 ||
		receipt.EffectiveGasPrice == nil || receipt.EffectiveGasPrice.Sign() <= 0 || !minedAt.After(cutoff) {
		return nil
	}
	// Arbitrum charges for posting to L1 in the receipt's gas units.
	wei := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), receipt.EffectiveGasPrice)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO redemption_fee_samples(hash,block_time,fee) VALUES(?,?,?)
 ON CONFLICT(hash) DO UPDATE SET block_time=excluded.block_time,fee=excluded.fee WHERE fee IS NULL`, hash.Hex(), minedAt.Unix(), wei.Bytes()); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM redemption_fee_samples WHERE block_time<=? OR hash IN
 (SELECT hash FROM redemption_fee_samples WHERE fee IS NOT NULL ORDER BY block_time DESC,hash LIMIT -1 OFFSET ?)`, cutoff.Unix(), maxFeeSamples)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *RedeemerDB) collectUsedFees(ctx context.Context, chain timedReceiptReader) error {
	now := time.Now()
	if _, err := s.db.ExecContext(ctx, "DELETE FROM redemption_fee_samples WHERE block_time<=?", now.Add(-feeWindow).Unix()); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT hash FROM redemption_fee_samples
 WHERE fee IS NULL AND block_time>? AND next_attempt<=? ORDER BY next_attempt,hash LIMIT 32`, now.Add(-feeWindow).Unix(), now.Unix())
	if err != nil {
		return err
	}
	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			rows.Close()
			return err
		}
		hashes = append(hashes, hash)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var result error
	for _, hash := range hashes {
		// Slow down repeated misses as an attempt ages, up to an hour.
		if _, err := s.db.ExecContext(ctx, `UPDATE redemption_fee_samples
 SET next_attempt=?1+min(3600,60+max(0,?1-block_time)/4) WHERE hash=?2`, time.Now().Unix(), hash); err != nil {
			return errors.Join(result, err)
		}
		receipt, minedAt, err := chain.FinalizedReceiptWithTime(ctx, common.HexToHash(hash))
		if err == nil && receipt != nil {
			err = s.recordFee(ctx, common.HexToHash(hash), receipt, minedAt)
		}
		if err == nil && receipt != nil {
			_, err = s.db.ExecContext(ctx, "DELETE FROM redemption_fee_samples WHERE hash=? AND fee IS NULL", hash)
		}
		result = errors.Join(result, err)
	}
	return result
}

type FeeEstimate struct {
	Wei       *big.Int
	ExpiresAt time.Time
}

func (s *RedeemerDB) FeeEstimate(ctx context.Context) (*FeeEstimate, error) {
	now := time.Now()
	rows, err := s.db.QueryContext(ctx, "SELECT block_time,fee FROM redemption_fee_samples WHERE fee IS NOT NULL AND block_time>? ORDER BY block_time DESC", now.Add(-feeWindow).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var costs []*big.Int
	expiresAt := now.Add(5 * time.Minute)
	for rows.Next() {
		var fee []byte
		var blockTime int64
		if err := rows.Scan(&blockTime, &fee); err != nil {
			return nil, err
		}
		costs = append(costs, new(big.Int).SetBytes(fee))
		if cutoff := time.Unix(blockTime, 0).Add(feeWindow); len(costs) == minFeeSamples && cutoff.Before(expiresAt) {
			expiresAt = cutoff
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(costs) < minFeeSamples {
		return nil, nil
	}
	slices.SortFunc(costs, (*big.Int).Cmp)
	return &FeeEstimate{Wei: costs[(95*len(costs)+99)/100-1], ExpiresAt: expiresAt}, nil
}

type feeEstimateResponse struct {
	Wei       string    `json:"fee_wei"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *RedeemerDB) feeEstimateHandler() http.HandlerFunc {
	var mu sync.Mutex
	var cached *FeeEstimate
	var cachedErr error
	var refreshAt time.Time
	estimate := func(ctx context.Context) (*FeeEstimate, error) {
		mu.Lock()
		defer mu.Unlock()
		if now := time.Now(); !now.Before(refreshAt) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			cached, cachedErr = s.FeeEstimate(ctx)
			refreshAt = now.Add(30 * time.Second)
			if cachedErr != nil {
				refreshAt = now.Add(5 * time.Second)
			} else if cached != nil && cached.ExpiresAt.Before(refreshAt) {
				refreshAt = cached.ExpiresAt
			}
		}
		return cached, cachedErr
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		fee, err := estimate(r.Context())
		if err != nil {
			http.Error(w, "redemption fee estimate unavailable", http.StatusServiceUnavailable)
			return
		}
		if fee == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(feeEstimateResponse{Wei: fee.Wei.String(), ExpiresAt: fee.ExpiresAt.UTC()})
	}
}

func (d *HTTPDestination) FeeEstimate(ctx context.Context) (*FeeEstimate, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.feeEndpoint, nil)
	if err != nil {
		return nil, err
	}
	res, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("redeemer fee estimate unavailable")
	}
	var body feeEstimateResponse
	if err := decodeJSON(http.MaxBytesReader(nil, res.Body, 1024), &body); err != nil {
		return nil, err
	}
	fee, ok := new(big.Int).SetString(body.Wei, 10)
	if !ok || fee.Sign() <= 0 || fee.BitLen() > 256 || fee.String() != body.Wei || body.ExpiresAt.IsZero() {
		return nil, errors.New("invalid redemption fee estimate")
	}
	return &FeeEstimate{Wei: fee, ExpiresAt: body.ExpiresAt}, nil
}
