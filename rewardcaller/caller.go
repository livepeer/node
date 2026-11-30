package rewardcaller

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/livepeer/node/eth"
)

// Outcomes of one orchestrator check; also the values of the outcome metric label.
const (
	outcomeRewarded        = "rewarded"
	outcomeAlreadyRewarded = "already_rewarded"
	outcomeUninitialized   = "round_not_initialized"
	outcomeInactive        = "inactive"
	outcomeUnauthorized    = "unauthorized"
	outcomeFailed          = "failed"
)

// chain is the protocol access one pass needs.
type chain interface {
	RewardStatus(context.Context, common.Address) (eth.RewardStatus, error)
	Reward(context.Context, common.Address) (common.Hash, error)
}

type rewardCheck struct {
	Orchestrator    common.Address
	Outcome         string
	Round           *big.Int
	LastRewardRound *big.Int
	Transaction     common.Hash
	Err             error
}

// stageError records where a check failed. Logs carry the stage and error kind,
// never raw error text, which may echo RPC responses.
type stageError struct {
	stage string
	err   error
}

func (e stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e stageError) Unwrap() error { return e.err }

func failureStage(err error) string {
	var s stageError
	if errors.As(err, &s) {
		return s.stage
	}
	return "unknown"
}

// pass checks the orchestrators in order, so one wallet's transactions stay sequential.
func pass(ctx context.Context, c chain, wallet common.Address, orchestrators []common.Address) []rewardCheck {
	results := make([]rewardCheck, 0, len(orchestrators))
	for _, orchestrator := range orchestrators {
		results = append(results, rewardOne(ctx, c, wallet, orchestrator))
	}
	return results
}

func rewardOne(ctx context.Context, c chain, wallet, orchestrator common.Address) rewardCheck {
	r := rewardCheck{Orchestrator: orchestrator}
	status, err := c.RewardStatus(ctx, orchestrator)
	if err != nil {
		r.Outcome, r.Err = outcomeFailed, stageError{"status", err}
		return r
	}
	r.Round, r.LastRewardRound = status.Round, status.LastRewardRound
	switch {
	case status.RewardCaller != wallet:
		// Checked every pass: an orchestrator can revoke or replace its caller at any time.
		r.Outcome = outcomeUnauthorized
	case !status.Active:
		r.Outcome = outcomeInactive
	case status.Rewarded():
		r.Outcome = outcomeAlreadyRewarded
	case !status.Initialized:
		r.Outcome = outcomeUninitialized
	default:
		r.Transaction, r.Err = c.Reward(ctx, orchestrator)
		r.Outcome = outcomeRewarded
		if r.Err != nil {
			r.Outcome = outcomeFailed
		} else {
			r.LastRewardRound = status.Round
		}
	}
	return r
}

// authorizedCount counts orchestrators whose status was read and that authorize this
// wallet; a failed read confirms nothing.
func authorizedCount(results []rewardCheck) int {
	count := 0
	for _, r := range results {
		if r.Round != nil && r.Outcome != outcomeUnauthorized {
			count++
		}
	}
	return count
}

// protocol submits delegated reward calls from the dedicated wallet.
type protocol struct {
	*eth.Contracts
	key     *eth.Key
	chainID *big.Int
	wait    eth.WaitOptions
}

// Reward plans rewardForTranscoder, which simulates the call first: an
// unauthorized caller or a round already rewarded fails before signing.
func (p protocol) Reward(ctx context.Context, orchestrator common.Address) (common.Hash, error) {
	plan, err := p.RewardForTranscoder(ctx, p.key.Address(), orchestrator)
	if err != nil {
		return common.Hash{}, stageError{"simulate", err}
	}
	signed, err := p.Prepare(ctx, plan, p.key, p.chainID)
	if err != nil {
		return common.Hash{}, stageError{"sign", err}
	}
	// Rewards are sent one at a time. After any failure the next nonce comes from
	// the node's pending count, so a transaction it never received leaves no gap
	// that would block every later reward from this wallet.
	if err = p.Broadcast(ctx, signed); err != nil {
		p.ResetNonceReservation(signed.From)
		return signed.Hash, stageError{"broadcast", err}
	}
	confirmation, err := p.WaitConfirmation(ctx, signed, p.key, p.wait, nil)
	if err != nil {
		p.ResetNonceReservation(signed.From)
		return signed.Hash, stageError{"confirm", err}
	}
	return confirmation.Hash, nil
}

var rewardForTranscoder = crypto.Keccak256([]byte("rewardForTranscoderWithHint(address,address,address)"))[:4]

// broadcastPolicy runs before every broadcast, including fee replacements: the
// sender must still be a dedicated wallet and the call must be a delegated
// reward to BondingManager. The service never sends plain reward().
func broadcastPolicy(c *eth.Contracts, chainID *big.Int) func(context.Context, *types.Transaction) error {
	return func(ctx context.Context, tx *types.Transaction) error {
		if tx.ChainId().Cmp(chainID) != 0 {
			return errors.New("reward transaction chain mismatch")
		}
		bonding, err := c.Resolve(ctx, "bondingManager")
		if err != nil {
			return err
		}
		if tx.To() == nil || *tx.To() != bonding || !bytes.HasPrefix(tx.Data(), rewardForTranscoder) {
			return errors.New("reward caller only broadcasts BondingManager.rewardForTranscoder")
		}
		sender, err := types.Sender(types.LatestSignerForChainID(chainID), tx)
		if err != nil {
			return errors.New("invalid reward transaction sender")
		}
		return c.CheckDedicatedWallet(ctx, sender)
	}
}
