package eth

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

type rewardChain struct {
	registered, active, initialized bool
	bonded, round, lastReward       int64
	rewardCaller                    common.Address
}

func rewardChainContracts(t *testing.T, state rewardChain) *Contracts {
	t.Helper()
	controller, bonding, rounds := common.HexToAddress("0x2000"), common.HexToAddress("0x2001"), common.HexToAddress("0x2002")
	boolean := func(v bool) string {
		if v {
			return "0x" + word(1)
		}
		return "0x" + word(0)
	}
	rpc := testRPC(t, func(method string, params []json.RawMessage) any {
		switch method {
		case "eth_getBlockByNumber":
			return &types.Header{Number: big.NewInt(1), Difficulty: new(big.Int), BaseFee: big.NewInt(1)}
		case "eth_call":
		default:
			t.Fatalf("unexpected RPC method %s", method)
		}
		var call struct {
			To    common.Address
			Input string
		}
		require.NoError(t, json.Unmarshal(params[0], &call))
		require.NotEqual(t, `"pending"`, string(params[1]), "reads must not simulate")
		sig := func(s string) bool { return strings.HasPrefix(call.Input, calldata(s)) }
		switch {
		case call.To == controller:
			for name, address := range map[string]common.Address{"BondingManager": bonding, "RoundsManager": rounds} {
				if call.Input == calldata("getContract(bytes32)", hexutil.Encode(crypto.Keccak256([]byte(name)))[2:]) {
					return "0x" + addressWord(address)
				}
			}
		case sig("isRegisteredTranscoder(address)"):
			return boolean(state.registered)
		case sig("isActiveTranscoder(address)"):
			return boolean(state.active)
		case sig("getDelegator(address)"):
			return "0x" + word(state.bonded) + strings.Repeat(word(0), 6)
		case sig("currentRound()"):
			require.Equal(t, rounds, call.To)
			return "0x" + word(state.round)
		case sig("currentRoundInitialized()"):
			return boolean(state.initialized)
		case sig("getTranscoder(address)"):
			return "0x" + word(state.lastReward) + strings.Repeat(word(0), 9)
		case sig("transcoderToRewardCaller(address)"):
			require.Equal(t, bonding, call.To)
			return "0x" + addressWord(state.rewardCaller)
		}
		t.Fatalf("unexpected contract call %s", call.Input)
		return nil
	})
	c, err := NewContracts(rpc, controller)
	require.NoError(t, err)
	return c
}

func TestCheckDedicatedWallet(t *testing.T) {
	wallet := common.HexToAddress("0x0100")
	for _, tc := range []struct {
		name  string
		state rewardChain
		want  error
	}{
		{"dedicated", rewardChain{}, nil},
		{"registered orchestrator", rewardChain{registered: true}, ErrDedicatedWalletIsOrchestrator},
		{"active orchestrator", rewardChain{active: true}, ErrDedicatedWalletIsOrchestrator},
		{"delegator", rewardChain{bonded: 1}, ErrDedicatedWalletHasStake},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := rewardChainContracts(t, tc.state).CheckDedicatedWallet(t.Context(), wallet)
			if tc.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestRewardStatus(t *testing.T) {
	caller := common.HexToAddress("0x0100")
	c := rewardChainContracts(t, rewardChain{active: true, initialized: true, round: 9, lastReward: 8, rewardCaller: caller})
	status, err := c.RewardStatus(t.Context(), common.HexToAddress("0x1003"))
	require.NoError(t, err)
	require.Equal(t, RewardStatus{Round: big.NewInt(9), Initialized: true, Active: true, LastRewardRound: big.NewInt(8), RewardCaller: caller}, status)
	require.False(t, status.Rewarded())
	status.LastRewardRound = big.NewInt(9)
	require.True(t, status.Rewarded())
}
