// Package rewardcaller runs the standalone delegated reward-calling service.
package rewardcaller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/j0sh/boa/pkg/boa"
	"github.com/livepeer/node/cmd/version"
	"github.com/livepeer/node/destination"
	"github.com/livepeer/node/eth"
	"github.com/livepeer/node/internal/observability"
	"github.com/livepeer/node/nodeconfig"
	"github.com/spf13/cobra"
)

type Params struct {
	ConfigFile string `name:"config" configfile:"optional-default" basepath:"source" default:"config.toml" boa:"noconfig" descr:"Configuration file; empty disables discovery"`
	nodeconfig.Settings
	MetricsListen           boa.HTTPBind    `default:"127.0.0.1:8943" descr:"Metrics and probe listener"`
	Account                 *common.Address `descr:"Dedicated reward caller wallet; must not be an orchestrator or hold bonded stake"`
	Orchestrators           []string        `optional:"true" descr:"Orchestrator addresses that authorized this wallet as their reward caller"`
	KeystoreFile            string          `basepath:"source" optional:"true" descr:"Encrypted geth reward caller account JSON file"`
	KeystorePassword        *string         `secret:"true" optional:"true" descr:"Keystore decryption password"`
	KeystorePasswordFile    string          `basepath:"source" secretfor:"KeystorePassword" descr:"Owner-only file containing exact password bytes"`
	RPCURL                  *url.URL        `name:"rpc-url" secret:"true" optional:"true"`
	RPCURLFile              string          `basepath:"source" name:"rpc-url-file" secretfor:"RPCURL"`
	ChainID                 *uint64         `min:"1"`
	Controller              *common.Address `name:"controller-address"`
	PollInterval            time.Duration   `default:"1m" descr:"Interval between reward checks"`
	RewardTxTimeout         time.Duration   `default:"5m" descr:"Transaction inclusion timeout"`
	RewardMaxTxReplacements int             `default:"1" min:"0" descr:"Maximum fee replacements per transaction"`
	RewardMaxFeePerGas      *uint256.Int    `descr:"Optional maximum fee in wei per gas"`
	PrintConfig             bool            `optional:"true" boa:"noconfig,noenv" descr:"Print audited redacted TOML configuration"`
}

func (p Params) Validate() error {
	if p.Network == "offchain" {
		return errors.New("reward caller requires an on-chain network")
	}
	if p.ChainID == nil || *p.ChainID == 0 || p.Controller == nil || *p.Controller == (common.Address{}) {
		return errors.New("reward caller requires chain-id and controller-address")
	}
	if p.KeystorePassword == nil && p.KeystorePasswordFile == "" {
		return errors.New("reward caller requires a keystore password or password file")
	}
	if !p.MetricsListen.IsValid() {
		return errors.New("metrics-listen requires an IP:port address")
	}
	if err := destination.ValidateURL(p.RPCURL); err != nil {
		return errors.New("reward caller requires a valid RPC URL")
	}
	if _, err := p.orchestrators(); err != nil {
		return err
	}
	if p.PollInterval < time.Second || p.RewardTxTimeout <= 0 || p.RewardMaxTxReplacements < 0 {
		return errors.New("poll interval must be at least 1s; transaction timeout must be positive and replacements nonnegative")
	}
	if p.RewardMaxFeePerGas != nil && p.RewardMaxFeePerGas.IsZero() {
		return errors.New("maximum reward fee must be positive")
	}
	return nil
}

func (p Params) orchestrators() ([]common.Address, error) {
	if len(p.Orchestrators) == 0 {
		return nil, errors.New("reward caller requires at least one orchestrator address")
	}
	addresses := make([]common.Address, 0, len(p.Orchestrators))
	for _, text := range p.Orchestrators {
		if !common.IsHexAddress(text) || common.HexToAddress(text) == (common.Address{}) {
			return nil, fmt.Errorf("invalid orchestrator address %q", text)
		}
		address := common.HexToAddress(text)
		if slices.Contains(addresses, address) {
			return nil, fmt.Errorf("duplicate orchestrator address %s", address)
		}
		addresses = append(addresses, address)
	}
	return addresses, nil
}

func Root(out, errOut io.Writer) *cobra.Command {
	p := new(Params)
	cmd := nodeconfig.Command("reward-caller", nodeconfig.Mainnet, boa.Cmd[Params]{Use: "livepeer-reward-caller", Short: "Standalone delegated reward caller", Version: version.String(), Params: p, RejectUnknown: true, Args: cobra.NoArgs,
		PostConfigFuncCtx: func(ctx *boa.HookContext, p *Params, _ *cobra.Command, _ []string) error {
			if p.Network == nodeconfig.Mainnet {
				nodeconfig.Default(ctx, &p.ChainID, new(uint64(42161)))
				nodeconfig.Default(ctx, &p.Controller, new(nodeconfig.Controller))
			}
			return nil
		}, RunFuncCtxE: func(ctx *boa.HookContext, p *Params, cmd *cobra.Command, _ []string) error {
			if p.PrintConfig {
				return toml.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"Network": p.Network, "MetricsListen": p.MetricsListen.String(), "Account": p.Account, "Orchestrators": p.Orchestrators, "ChainID": p.ChainID, "Controller": p.Controller, "PollInterval": p.PollInterval.String(), "RewardTxTimeout": p.RewardTxTimeout.String(), "RewardMaxTxReplacements": p.RewardMaxTxReplacements, "RewardMaxFeePerGas": p.RewardMaxFeePerGas})
			}
			if err := p.Validate(); err != nil {
				return boa.NewUserInputError(err)
			}
			return Serve(cmd.Context(), *p, cmd.ErrOrStderr())
		}}, &p.ConfigFile).ToCobra()
	cmd.SetOut(out)
	cmd.SetErr(errOut)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.InitDefaultCompletionCmd()
	return cmd
}

func authorizationHint(wallet common.Address) string {
	return fmt.Sprintf("run 'livepeer chain orchestrator reward-caller set %s --submit' with the orchestrator wallet", wallet.Hex())
}

func Serve(parent context.Context, p Params, logOut io.Writer) (result error) {
	if err := p.Validate(); err != nil {
		return err
	}
	orchestrators, _ := p.orchestrators()
	ctx, cancel := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(logOut, nil)).With("component", "reward-caller")
	metrics := observability.New("reward-caller")
	key, err := eth.OpenAccount(p.KeystoreDir(), p.KeystoreFile, p.KeystorePassword, p.KeystorePasswordFile, p.Account)
	if err != nil {
		return fmt.Errorf("open reward caller wallet: %w", err)
	}
	wallet := key.Address()
	if slices.Contains(orchestrators, wallet) {
		return fmt.Errorf("reward caller wallet %s is a configured orchestrator; use a dedicated wallet", wallet)
	}
	rpc, err := eth.NewRPC(p.RPCURL, nil)
	if err != nil {
		return err
	}
	defer rpc.Close()
	rpc.SetObserver(metrics.RPC)
	id := new(big.Int).SetUint64(*p.ChainID)
	if err = rpc.CheckChainID(ctx, id); err != nil {
		return err
	}
	contracts, err := eth.NewContracts(rpc, *p.Controller)
	if err != nil {
		return err
	}
	if p.RewardMaxFeePerGas != nil {
		contracts.MaxFeePerGas = p.RewardMaxFeePerGas.ToBig()
	}
	if err = contracts.CheckDedicatedWallet(ctx, wallet); err != nil {
		return fmt.Errorf("check dedicated reward caller wallet: %w", err)
	}
	authorized := 0
	for _, orchestrator := range orchestrators {
		status, err := contracts.RewardStatus(ctx, orchestrator)
		if err != nil {
			return fmt.Errorf("read reward status for %s: %w", orchestrator, err)
		}
		if status.RewardCaller == wallet {
			authorized++
			continue
		}
		logger.Warn("orchestrator has not authorized this wallet; skipping it", "event", "unauthorized", "orchestrator", orchestrator, "reward_caller", status.RewardCaller, "fix", authorizationHint(wallet))
	}
	if authorized == 0 {
		return fmt.Errorf("no configured orchestrator authorizes %s as its reward caller; %s", wallet, authorizationHint(wallet))
	}
	contracts.BeforeBroadcast = broadcastPolicy(contracts, id)
	caller := protocol{Contracts: contracts, key: key, chainID: id, wait: eth.WaitOptions{Timeout: p.RewardTxTimeout, MaxReplacements: uint64(p.RewardMaxTxReplacements)}}

	// A pass may wait for every transaction, including fee replacements.
	staleAfter := 2*p.PollInterval + time.Duration(len(orchestrators)*(p.RewardMaxTxReplacements+1))*p.RewardTxTimeout
	var status struct {
		sync.Mutex
		completed time.Time
		ready     bool
	}
	isReady := func() bool {
		status.Lock()
		defer status.Unlock()
		return status.ready && time.Since(status.completed) < staleAfter
	}
	metricListener, err := net.Listen("tcp", p.MetricsListen.String())
	if err != nil {
		return err
	}
	defer metricListener.Close()
	probe := http.NewServeMux()
	probe.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	probe.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !isReady() {
			http.Error(w, "reward caller dependencies unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	probe.Handle("GET /metrics", metrics.Handler())
	server := &http.Server{Handler: probe, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 1 << 16, MaxHeaderValueCount: 128}
	var workers sync.WaitGroup
	errs := make(chan error, 1)
	workers.Go(func() { errs <- server.Serve(metricListener) })
	workers.Go(func() {
		ticker := time.NewTicker(p.PollInterval)
		defer ticker.Stop()
		previous := map[common.Address]string{}
		for {
			work := eth.WithRPCWork(ctx, "background")
			check, done := context.WithTimeout(work, 30*time.Second)
			walletErr := contracts.CheckDedicatedWallet(check, wallet)
			done()
			var results []rewardCheck
			if walletErr != nil {
				reason := observability.ErrorKind(walletErr)
				if errors.Is(walletErr, eth.ErrDedicatedWalletIsOrchestrator) || errors.Is(walletErr, eth.ErrDedicatedWalletHasStake) {
					reason = "wallet_not_dedicated"
				}
				logger.Error("reward caller wallet check failed; skipping pass", "event", "wallet_check", "error_kind", reason)
			} else {
				results = pass(work, caller, wallet, orchestrators)
			}
			usable := 0
			for _, r := range results {
				labels := observability.Labels{"orchestrator": r.Orchestrator.Hex()}
				metrics.Add("reward_caller_checks_total", 1, labels.With("outcome", r.Outcome))
				if r.Round != nil {
					metrics.Gauge("reward_caller_authorized", labels).Set(observability.Bool(r.Outcome != outcomeUnauthorized))
				}
				if r.LastRewardRound != nil {
					metrics.Gauge("reward_caller_last_reward_round", labels).Set(float64(r.LastRewardRound.Uint64()))
				}
				if r.Outcome != outcomeUnauthorized {
					usable++
				}
				logResult(logger, r, previous[r.Orchestrator], wallet)
				previous[r.Orchestrator] = r.Outcome
			}
			check, done = context.WithTimeout(work, 15*time.Second)
			balance, balanceErr := rpc.BalanceAt(check, wallet, nil)
			done()
			funded := balanceErr == nil && balance.Sign() > 0
			if balanceErr == nil {
				metrics.Gauge("reward_caller_gas_balance_eth", nil).Set(observability.ETH(new(big.Rat).SetInt(balance)))
			}
			status.Lock()
			status.completed = time.Now()
			status.ready = walletErr == nil && funded && usable > 0
			status.Unlock()
			metrics.Gauge("reward_caller_last_pass_timestamp_seconds", nil).Set(float64(time.Now().Unix()))
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	logger.Info("reward caller started", "event", "started", "wallet", wallet, "orchestrators", len(orchestrators), "authorized", authorized, "metrics_listen", p.MetricsListen)
	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	}
	cancel()
	shutdown, done := context.WithTimeout(context.Background(), 15*time.Second)
	defer done()
	if err = server.Shutdown(shutdown); err != nil {
		result = errors.Join(result, err)
		_ = server.Close()
	}
	workers.Wait()
	return result
}

// logResult logs transactions and failures every time, and steady states only
// when they change, so a skipped orchestrator does not log every poll.
func logResult(logger *slog.Logger, r rewardCheck, previous string, wallet common.Address) {
	attrs := []any{"event", "reward_check", "orchestrator", r.Orchestrator, "outcome", r.Outcome}
	if r.Round != nil {
		attrs = append(attrs, "round", r.Round.String())
	}
	switch r.Outcome {
	case outcomeRewarded:
		logger.Info("called reward", append(attrs, "transaction", r.Transaction)...)
	case outcomeFailed:
		if r.Transaction != (common.Hash{}) {
			attrs = append(attrs, "transaction", r.Transaction)
		}
		logger.Error("reward check failed", append(attrs, "stage", failureStage(r.Err), "error_kind", observability.ErrorKind(r.Err))...)
	case outcomeUnauthorized:
		if previous != r.Outcome {
			logger.Warn("orchestrator has not authorized this wallet; skipping it", append(attrs, "fix", authorizationHint(wallet))...)
		}
	default:
		if previous != r.Outcome {
			logger.Info("reward state changed", attrs...)
		}
	}
}
