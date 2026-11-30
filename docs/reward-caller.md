# Running a reward caller

A reward caller calls reward every round for one or more orchestrators from a
dedicated wallet, so no orchestrator key stays unlocked on a machine. It uses
delegated reward calls: each orchestrator authorizes the wallet once, and the
service only ever calls `rewardForTranscoder`, never `reward`.

The wallet must not be a registered or active orchestrator and must hold no
bonded stake. The service refuses to start otherwise, checks again every pass,
and checks the signer of every transaction before broadcasting it. Fund the
wallet with a small amount of ETH for gas.

## Set up

1. Create the wallet; see [keystore setup](configuration.md#prepare-a-keystore):

   ```sh
   livepeer chain account create
   ```

2. Authorize it from each orchestrator wallet, once:

   ```sh
   livepeer chain orchestrator reward-caller set 0xREWARD_CALLER_WALLET --submit
   ```

3. List the orchestrators in
   [the example configuration](../configs/reward-caller/config.example.toml),
   set the wallet's keystore and RPC connection, then run:

   ```sh
   livepeer reward-caller --config /etc/livepeer/reward-caller.toml
   ```

Startup fails if no listed orchestrator authorizes the wallet. Orchestrators
that have not authorized it are skipped and logged with the command to fix it.

## How it works

Every `PollInterval` (default `1m`) the service checks the listed orchestrators
in order. It skips an orchestrator whose reward caller is no longer this wallet,
that is inactive, that was already rewarded this round, or whose round is not
initialized yet. Otherwise it simulates, signs, broadcasts, and waits for the
delegated reward call, replacing the fee up to `RewardMaxTxReplacements` times.

State is read from the chain on every pass, so restarts are safe and no database
is needed. The service does not initialize rounds; reward calls wait until
someone has.

## Probes and metrics

`MetricsListen` defaults to `127.0.0.1:8943` and serves `/healthz`, `/readyz`,
and `/metrics`. Readiness requires a dedicated wallet with a positive gas
balance, at least one orchestrator that authorizes it, and a recent pass.

| Metric | Meaning |
| --- | --- |
| `reward_caller_checks_total{orchestrator,outcome}` | One per orchestrator per pass: `rewarded`, `already_rewarded`, `round_not_initialized`, `inactive`, `unauthorized`, or `failed`. |
| `reward_caller_last_reward_round{orchestrator}` | Last round rewarded onchain. |
| `reward_caller_authorized{orchestrator}` | `1` while the orchestrator authorizes this wallet. |
| `reward_caller_gas_balance_eth` | Wallet balance. |
| `reward_caller_last_pass_timestamp_seconds` | Completion time of the last pass. |

Alert on growing `failed` outcomes, an active orchestrator whose last reward
round stays behind late in a round, or a low gas balance. Failure logs carry a
`stage` (`status`, `simulate`, `sign`, `broadcast`, or `confirm`) and an
`error_kind`.

## Manual reward calls

`livepeer chain reward call` still works with an orchestrator wallet for a
one-off call. Do not schedule it with the orchestrator wallet; that leaves the
key and its password on the machine. Run this service with a dedicated wallet
instead.
