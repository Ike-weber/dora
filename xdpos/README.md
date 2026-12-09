# Dora for XDPoS (PQ devnets)

This fork lets [dora](https://github.com/ethpandaops/dora) explore an **XDPoS 2.0**
chain — including the post-quantum (ML-DSA / FN-DSA / SLH-DSA) devnets 20199–20202.

XDPoS has no beacon chain, so dora is not modified. Instead, `xdpos-beacon`
(`cmd/xdpos-beacon`, package `xdpos/`) reads an XDC node's JSON-RPC and serves the
**Ethereum beacon-node REST API** that dora consumes. dora believes it is talking to
a Fulu beacon node.

```
XDC node (eth + XDPoS RPC) ──► xdpos-beacon :5052 ──► dora-explorer :8090
                         └──────────────── (execution API, optional) ──┘
```

## Quick start

```bash
# 1. adapter (comma-separate several nodes for failover)
go build -o bin/xdpos-beacon ./cmd/xdpos-beacon
bin/xdpos-beacon --rpc http://127.0.0.1:38101,http://127.0.0.1:38102 \
                 --genesis /path/to/genesis.json --listen 127.0.0.1:5052

# 2. dora (needs the UI bundle: `make build`, or use a release binary of upstream dora)
dora-explorer -config xdpos/config/dora-xdpos.config.yml
```

`xdpos/run-devnet.sh` does both against net 20200. Open http://localhost:8090.

## How XDPoS is mapped onto the beacon model

| Beacon concept | XDPoS source |
|---|---|
| slot | V1: block number. V2: `switchBlock + round` → a timed-out round is a **missed slot** |
| block root | the XDC block hash (so dora links match the chain) |
| epoch | 10 rounds by default (`--slots-per-epoch`, must divide the 900-round XDPoS epoch) |
| validator | every XDPoS candidate seen in `XDPoS_getMasternodesByNumber` (masternodes, penalty, standby); index = order of first appearance, persisted in `<datadir>/registry-<chainId>.json`, listed at `/xdpos/registry` |
| withdrawal credentials | `0x02…<masternode address>` |
| balance | candidate stake from the 0x88 validator contract (`getCandidateCap`) |
| proposer duties | Fulu `proposer_lookahead` = XDPoS leader `masternodes[(round % 900) % N]` → dora shows real proposers and real missed rounds |
| attestation | the QC in block *n* certifies block *n−1*: one attestation with a bit per committee member that **signed the QC** (ECDSA signers recovered; PQ signers from the QC signer bitmap) |
| sync aggregate | QC signers over a sync committee made of all validators |
| finality | XDPoS 3-chain commit (`Committed` flag), reported `--finality-lag-epochs` (default 3) behind, because dora only builds its validator set from not-yet-finalized epochs |
| graffiti | `XDPoS r<round> QC <signers>/<masternodes> <ECDSA\|PQ>` |
| execution payload | the XDC block: header fields + transactions; `extra_data` holds the first 32 bytes only (PQ QCs make it ~12 KB) |
| BLS pubkey | deterministic BLS key derived from the address (dora aggregates sync-committee keys; XDPoS itself signs with secp256k1 / ML-DSA) |

The genesis time reported to dora is **aligned** so that the head slot is "now"
when the adapter starts (`--align-clock`, default on). Rounds are not wall-clock
seconds (a timeout takes 10 s, devnets pause), so with the real genesis time dora's
clock would run days ahead of the chain. Restart the adapter to re-align after long
stalls. Real block times are in the execution payload.

## Flags

| flag | default | |
|---|---|---|
| `--rpc` | `http://127.0.0.1:8545` | XDC RPC URL(s), comma separated for failover. Needs `XDPoS`; `admin` is used for peers if present |
| `--genesis` | – | genesis.json; without it the V2 switch block is found by binary search and epoch = 900 |
| `--slots-per-epoch` | 10 | dora loads at most one state per 2 s, so keep epochs ≥ ~5 s |
| `--finality-lag-epochs` | 3 | see table |
| `--align-clock` | true | see above |
| `--replay-from N` | 0 | demo/test: present block N as head, then advance at wall-clock pace up to the real head (useful for stopped devnets) |
| `--datadir` | `./xdpos-beacon-data` | validator registry |

## Known differences / limits

- Beacon committees put each validator in **one** slot per epoch, while every
  masternode votes every round. Dora's per-validator attestation view therefore
  samples one round per epoch; the full picture is the per-block graffiti
  (`QC 4/5`) and the sync aggregate bits.
- Dora runs its own Ethereum epoch transition on the served states, so balances
  show small simulated rewards/penalties on top of the real stake.
- The first V2 epoch (rounds 1–899) of net 20200 shows ~20 % leader mismatches:
  `XDPoS_getMasternodesByNumber` reports an order there that does not match the
  sealers. Later epochs match 100 % (checked on 20200).
- No blobs, deposits, exits or withdrawals (empty lists). Signatures are zero /
  the G2 point at infinity; dora does not verify them.
- dora's state replay (`replay: state root mismatch … falling back to API`) is
  expected: state roots are synthetic (`"XDPS" | number | hash`) and dora falls
  back to the adapter's state.
- In `--replay-from` mode dora's execution client is reported "not ready"
  (its head is ahead of the replayed beacon head); harmless.
- Serve SSZ (dora's default). Do **not** set `killSwitch.disableSSZRequests`:
  go-eth2-client's agnostic JSON block decoder fails on the standard envelope.
