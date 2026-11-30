package rewardcaller

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/j0sh/boa/pkg/boa"
	"github.com/livepeer/node/eth"
	"github.com/livepeer/node/internal/test"
	"github.com/livepeer/node/nodeconfig"
	"github.com/stretchr/testify/require"
)

var orchestrator = common.HexToAddress("0x1003")

type fakeChain struct {
	status map[common.Address]eth.RewardStatus
	err    error
	reward error
	calls  []common.Address
}

func (f *fakeChain) RewardStatus(_ context.Context, a common.Address) (eth.RewardStatus, error) {
	return f.status[a], f.err
}

func (f *fakeChain) Reward(_ context.Context, a common.Address) (common.Hash, error) {
	f.calls = append(f.calls, a)
	return common.HexToHash("0xabc"), f.reward
}

func TestPassOutcomes(t *testing.T) {
	wallet := common.HexToAddress("0x0100")
	ready := eth.RewardStatus{Round: big.NewInt(9), Initialized: true, Active: true, LastRewardRound: big.NewInt(8), RewardCaller: wallet}
	with := func(change func(*eth.RewardStatus)) eth.RewardStatus {
		s := ready
		change(&s)
		return s
	}
	for _, tc := range []struct {
		name    string
		status  eth.RewardStatus
		err     error
		reward  error
		outcome string
		calls   int
		stage   string
	}{
		{"rewards once per round", ready, nil, nil, outcomeRewarded, 1, ""},
		{"not authorized or revoked", with(func(s *eth.RewardStatus) { s.RewardCaller = common.HexToAddress("0x0200") }), nil, nil, outcomeUnauthorized, 0, ""},
		{"inactive", with(func(s *eth.RewardStatus) { s.Active = false }), nil, nil, outcomeInactive, 0, ""},
		{"already rewarded", with(func(s *eth.RewardStatus) { s.LastRewardRound = big.NewInt(9) }), nil, nil, outcomeAlreadyRewarded, 0, ""},
		{"round not initialized", with(func(s *eth.RewardStatus) { s.Initialized = false }), nil, nil, outcomeUninitialized, 0, ""},
		{"status unavailable", ready, errors.New("rpc down"), nil, outcomeFailed, 0, "status"},
		{"transaction fails", ready, nil, stageError{"confirm", errors.New("transaction reverted")}, outcomeFailed, 1, "confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeChain{status: map[common.Address]eth.RewardStatus{orchestrator: tc.status}, err: tc.err, reward: tc.reward}
			results := pass(t.Context(), f, wallet, []common.Address{orchestrator})
			require.Len(t, results, 1)
			require.Equal(t, tc.outcome, results[0].Outcome)
			require.Len(t, f.calls, tc.calls)
			if tc.stage != "" {
				require.Equal(t, tc.stage, failureStage(results[0].Err))
			} else {
				require.NoError(t, results[0].Err)
			}
			if tc.outcome == outcomeRewarded {
				require.Equal(t, big.NewInt(9), results[0].LastRewardRound)
			}
		})
	}
}

func bindAddress(t *testing.T) boa.HTTPBind {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	var bind boa.HTTPBind
	require.NoError(t, bind.UnmarshalText([]byte(address)))
	return bind
}

func serviceParams(t *testing.T, f *test.RedemptionRPC) Params {
	t.Helper()
	file, password := test.WriteFixedKeystore(t)
	key, err := eth.OpenKeystoreFile(file, password)
	require.NoError(t, err)
	f.Mu.Lock()
	f.Wallet, f.RewardCaller = key.Address(), key.Address()
	f.Mu.Unlock()
	rpc, err := url.Parse(f.Server.URL)
	require.NoError(t, err)
	id := uint64(1)
	controller := common.HexToAddress("0x1000")
	return Params{Settings: nodeconfig.Settings{Network: "test", DataDir: t.TempDir()}, MetricsListen: bindAddress(t), Orchestrators: []string{orchestrator.Hex()}, KeystoreFile: file, KeystorePasswordFile: password, RPCURL: rpc, ChainID: &id, Controller: &controller, PollInterval: time.Second, RewardTxTimeout: time.Second, RewardMaxTxReplacements: 1}
}

func TestValidateOrchestrators(t *testing.T) {
	f := test.NewRedemptionRPC(t)
	for _, tc := range []struct {
		orchestrators []string
		error         string
	}{
		{nil, "at least one orchestrator"},
		{[]string{"not-an-address"}, "invalid orchestrator address"},
		{[]string{common.Address{}.Hex()}, "invalid orchestrator address"},
		{[]string{orchestrator.Hex(), orchestrator.Hex()}, "duplicate orchestrator"},
	} {
		p := serviceParams(t, f)
		p.Orchestrators = tc.orchestrators
		require.ErrorContains(t, p.Validate(), tc.error)
	}
	p := serviceParams(t, f)
	p.PollInterval = time.Millisecond
	require.ErrorContains(t, p.Validate(), "poll interval")
	require.NoError(t, serviceParams(t, f).Validate())
}

func TestServeRefusesWalletsThatControlStake(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*test.RedemptionRPC, *Params)
		error string
	}{
		{"registered orchestrator", func(f *test.RedemptionRPC, _ *Params) { f.Registered = true }, "registered or active as an orchestrator"},
		{"active orchestrator", func(f *test.RedemptionRPC, _ *Params) { f.WalletActive = true }, "registered or active as an orchestrator"},
		{"delegator", func(f *test.RedemptionRPC, _ *Params) { f.Bonded = 1 }, "bonded stake"},
		{"configured as an orchestrator", func(f *test.RedemptionRPC, p *Params) {
			p.Orchestrators = append(p.Orchestrators, f.Wallet.Hex())
		}, "is a configured orchestrator"},
		{"no orchestrator authorizes it", func(f *test.RedemptionRPC, _ *Params) { f.RewardCaller = common.HexToAddress("0x0200") }, "reward-caller set"},
		{"wrong chain", func(_ *test.RedemptionRPC, p *Params) { *p.ChainID = 2 }, "chain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := test.NewRedemptionRPC(t)
			p := serviceParams(t, f)
			f.Mu.Lock()
			tc.setup(f, &p)
			f.Mu.Unlock()
			require.ErrorContains(t, Serve(t.Context(), p, io.Discard), tc.error)
			require.Empty(t, f.Transactions(), "refused wallets never sign")
		})
	}
}

func TestServeCallsRewardOncePerRound(t *testing.T) {
	f := test.NewRedemptionRPC(t)
	p := serviceParams(t, f)
	f.Mu.Lock()
	f.MineAfter = 1
	f.OnSend = func(*types.Transaction) { f.LastRewardRound = f.Round } // OnSend runs under f.Mu.
	f.Mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	var logs safeBuffer
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, p, &logs) }()
	ready := func() bool {
		response, err := http.Get("http://" + p.MetricsListen.String() + "/readyz")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return response.StatusCode == http.StatusOK
	}
	require.Eventually(t, ready, 5*time.Second, 20*time.Millisecond, "logs: %s", logs.String())
	sent := f.Transactions()
	require.Len(t, sent, 1)
	require.True(t, bytes.HasPrefix(sent[0].Data(), rewardForTranscoder), "only delegated reward is sent")
	signer := types.LatestSignerForChainID(big.NewInt(1))
	sender, err := types.Sender(signer, sent[0])
	require.NoError(t, err)
	require.Equal(t, f.Wallet, sender)
	require.Contains(t, logs.String(), "called reward")

	// The next pass sees the round rewarded and sends nothing.
	time.Sleep(1500 * time.Millisecond)
	require.Len(t, f.Transactions(), 1)
	require.Contains(t, logs.String(), "outcome=already_rewarded")
	cancel()
	require.NoError(t, <-done)
}

func TestBroadcastPolicy(t *testing.T) {
	f := test.NewRedemptionRPC(t)
	p := serviceParams(t, f)
	key, err := eth.OpenKeystoreFile(p.KeystoreFile, p.KeystorePasswordFile)
	require.NoError(t, err)
	rpc, err := eth.NewRPC(p.RPCURL, nil)
	require.NoError(t, err)
	t.Cleanup(rpc.Close)
	contracts, err := eth.NewContracts(rpc, *p.Controller)
	require.NoError(t, err)
	bonding, err := contracts.Resolve(t.Context(), "bondingManager")
	require.NoError(t, err)
	id := big.NewInt(1)
	policy := broadcastPolicy(contracts, id)
	sign := func(to common.Address, data []byte, chainID *big.Int) *types.Transaction {
		tx, err := key.SignTxForChain(types.NewTx(&types.DynamicFeeTx{ChainID: chainID, To: &to, Data: data, Gas: 21000, GasFeeCap: big.NewInt(1), GasTipCap: big.NewInt(1)}), chainID)
		require.NoError(t, err)
		return tx
	}
	reward := append(append([]byte{}, rewardForTranscoder...), make([]byte, 96)...)
	require.NoError(t, policy(t.Context(), sign(bonding, reward, id)))
	require.ErrorContains(t, policy(t.Context(), sign(common.HexToAddress("0x9999"), reward, id)), "only broadcasts")
	require.ErrorContains(t, policy(t.Context(), sign(bonding, []byte{0x22, 0x8c, 0xb7, 0x33}, id)), "only broadcasts")
	require.ErrorContains(t, policy(t.Context(), sign(bonding, reward, big.NewInt(2))), "chain mismatch")
	f.Mu.Lock()
	f.Registered = true
	f.Mu.Unlock()
	require.ErrorIs(t, policy(t.Context(), sign(bonding, reward, id)), eth.ErrDedicatedWalletIsOrchestrator)
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRewardReusesNonceAfterRejectedBroadcast(t *testing.T) {
	f := test.NewRedemptionRPC(t)
	p := serviceParams(t, f)
	key, err := eth.OpenKeystoreFile(p.KeystoreFile, p.KeystorePasswordFile)
	require.NoError(t, err)
	rpc, err := eth.NewRPC(p.RPCURL, nil)
	require.NoError(t, err)
	t.Cleanup(rpc.Close)
	contracts, err := eth.NewContracts(rpc, *p.Controller)
	require.NoError(t, err)
	caller := protocol{Contracts: contracts, key: key, chainID: big.NewInt(1), wait: eth.WaitOptions{Timeout: time.Second}}
	f.Mu.Lock()
	f.RejectNext, f.MineAfter = true, 2
	f.Mu.Unlock()
	_, err = caller.Reward(t.Context(), orchestrator)
	require.Equal(t, "broadcast", failureStage(err))
	_, err = caller.Reward(t.Context(), orchestrator)
	require.NoError(t, err)
	sent := f.Transactions()
	require.Len(t, sent, 2)
	require.Equal(t, sent[0].Nonce(), sent[1].Nonce(), "a rejected transaction must not leave a nonce gap")
}

func TestReadinessCountsOnlyConfirmedAuthorization(t *testing.T) {
	round := big.NewInt(9)
	require.Zero(t, authorizedCount([]rewardCheck{{Outcome: outcomeFailed}, {Outcome: outcomeUnauthorized, Round: round}}),
		"failed status reads and unauthorized orchestrators confirm nothing")
	require.Equal(t, 2, authorizedCount([]rewardCheck{{Outcome: outcomeAlreadyRewarded, Round: round}, {Outcome: outcomeFailed, Round: round}, {Outcome: outcomeFailed}}))
}
