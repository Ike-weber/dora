package xdpos

import (
	"fmt"
	"strconv"

	"github.com/ethpandaops/dora/clients/consensus"
	"github.com/ethpandaops/dora/utils"
	"github.com/ethpandaops/go-eth2-client/spec/phase0"
	dynssz "github.com/pk910/dynamic-ssz"
	"gopkg.in/yaml.v2"
)

const farFutureEpoch = "18446744073709551615"

// FarFuture is FAR_FUTURE_EPOCH.
const FarFuture = phase0.Epoch(^uint64(0))

// ForkVersion builds a fork version that encodes the fork index and chain id:
// [fork, 'X', chainId>>8, chainId].
func ForkVersion(fork byte, chainID uint64) phase0.Version {
	return phase0.Version{fork, 0x58, byte(chainID >> 8), byte(chainID)}
}

// Spec is the synthetic beacon spec served for an XDPoS chain.
type Spec struct {
	Values        map[string]any // beacon-API /eth/v1/config/spec values (strings / lists)
	Chain         *consensus.ChainSpec
	DynSsz        *dynssz.DynSsz
	SlotsPerEpoch uint64
}

// BuildSpec creates the spec: Fulu from genesis (for proposer_lookahead), a
// minimal-sized preset (small states), 1 slot per round.
func BuildSpec(chainID uint64, genesisTime uint64, slotSeconds uint64, slotsPerEpoch uint64) (*Spec, error) {
	fv := func(fork byte) string { v := ForkVersion(fork, chainID); return fmt.Sprintf("%#x", v[:]) }
	u := func(v uint64) string { return strconv.FormatUint(v, 10) }
	values := map[string]any{
		"PRESET_BASE": "minimal",
		"CONFIG_NAME": fmt.Sprintf("xdpos-%d", chainID),

		"TERMINAL_TOTAL_DIFFICULTY":            "0",
		"TERMINAL_BLOCK_HASH":                  "0x0000000000000000000000000000000000000000000000000000000000000000",
		"TERMINAL_BLOCK_HASH_ACTIVATION_EPOCH": farFutureEpoch,

		"MIN_GENESIS_ACTIVE_VALIDATOR_COUNT": "1",
		"MIN_GENESIS_TIME":                   u(genesisTime),
		"GENESIS_FORK_VERSION":               fv(0),
		"GENESIS_DELAY":                      "0",

		"ALTAIR_FORK_VERSION": fv(1), "ALTAIR_FORK_EPOCH": "0",
		"BELLATRIX_FORK_VERSION": fv(2), "BELLATRIX_FORK_EPOCH": "0",
		"CAPELLA_FORK_VERSION": fv(3), "CAPELLA_FORK_EPOCH": "0",
		"DENEB_FORK_VERSION": fv(4), "DENEB_FORK_EPOCH": "0",
		"ELECTRA_FORK_VERSION": fv(5), "ELECTRA_FORK_EPOCH": "0",
		"FULU_FORK_VERSION": fv(6), "FULU_FORK_EPOCH": "0",
		"GLOAS_FORK_VERSION": fv(7), "GLOAS_FORK_EPOCH": farFutureEpoch,
		"HEZE_FORK_VERSION": fv(8), "HEZE_FORK_EPOCH": farFutureEpoch,

		"SECONDS_PER_SLOT":                    u(slotSeconds),
		"SLOT_DURATION_MS":                    u(slotSeconds * 1000),
		"SECONDS_PER_ETH1_BLOCK":              u(slotSeconds),
		"MIN_VALIDATOR_WITHDRAWABILITY_DELAY": "256",
		"SHARD_COMMITTEE_PERIOD":              "64",
		"ETH1_FOLLOW_DISTANCE":                "16",

		"INACTIVITY_SCORE_BIAS":                "4",
		"INACTIVITY_SCORE_RECOVERY_RATE":       "16",
		"EJECTION_BALANCE":                     "16000000000",
		"MIN_PER_EPOCH_CHURN_LIMIT":            "2",
		"CHURN_LIMIT_QUOTIENT":                 "32",
		"MAX_PER_EPOCH_ACTIVATION_CHURN_LIMIT": "4",

		"PROPOSER_SCORE_BOOST":                "40",
		"REORG_HEAD_WEIGHT_THRESHOLD":         "20",
		"REORG_PARENT_WEIGHT_THRESHOLD":       "160",
		"REORG_MAX_EPOCHS_SINCE_FINALIZATION": "2",
		"PROPOSER_REORG_CUTOFF_BPS":           "1667",
		"AGGREGATE_DUE_BPS":                   "6667",
		"ATTESTATION_DUE_BPS":                 "3333",
		"CONTRIBUTION_DUE_BPS":                "6667",
		"SYNC_MESSAGE_DUE_BPS":                "3333",

		// the XDPoS validator (staking) contract
		"DEPOSIT_CHAIN_ID":         u(chainID),
		"DEPOSIT_NETWORK_ID":       u(chainID),
		"DEPOSIT_CONTRACT_ADDRESS": "0x0000000000000000000000000000000000000088",

		"MAX_PAYLOAD_SIZE":                   "10485760",
		"MAX_REQUEST_BLOCKS":                 "1024",
		"EPOCHS_PER_SUBNET_SUBSCRIPTION":     "256",
		"ATTESTATION_PROPAGATION_SLOT_RANGE": "32",
		"MAXIMUM_GOSSIP_CLOCK_DISPARITY":     "500",
		"MESSAGE_DOMAIN_INVALID_SNAPPY":      "0x00000000",
		"MESSAGE_DOMAIN_VALID_SNAPPY":        "0x01000000",
		"SUBNETS_PER_NODE":                   "2",
		"ATTESTATION_SUBNET_COUNT":           "64",
		"ATTESTATION_SUBNET_EXTRA_BITS":      "0",

		"MAX_REQUEST_BLOCKS_DENEB":              "128",
		"MIN_EPOCHS_FOR_BLOB_SIDECARS_REQUESTS": "4096",
		"BLOB_SIDECAR_SUBNET_COUNT":             "6",
		"MAX_BLOBS_PER_BLOCK":                   "6",

		"MIN_PER_EPOCH_CHURN_LIMIT_ELECTRA":         "64000000000",
		"MAX_PER_EPOCH_ACTIVATION_EXIT_CHURN_LIMIT": "128000000000",
		"BLOB_SIDECAR_SUBNET_COUNT_ELECTRA":         "9",
		"MAX_BLOBS_PER_BLOCK_ELECTRA":               "9",

		"MIN_EPOCHS_FOR_DATA_COLUMN_SIDECARS_REQUESTS": "4096",
		"NUMBER_OF_CUSTODY_GROUPS":                     "128",
		"DATA_COLUMN_SIDECAR_SUBNET_COUNT":             "128",
		"SAMPLES_PER_SLOT":                             "8",
		"CUSTODY_REQUIREMENT":                          "4",
		"VALIDATOR_CUSTODY_REQUIREMENT":                "8",
		"BALANCE_PER_ADDITIONAL_CUSTODY_GROUP":         "32000000000",

		// preset (minimal sizes keep synthetic states tiny)
		// at most one committee per slot; the active validators are split over the
		// epoch (XDPoS: every masternode votes every round; dora samples one per epoch)
		"MAX_COMMITTEES_PER_SLOT":          "64",
		"TARGET_COMMITTEE_SIZE":            "128",
		"MAX_VALIDATORS_PER_COMMITTEE":     "2048",
		"SHUFFLE_ROUND_COUNT":              "10",
		"HYSTERESIS_QUOTIENT":              "4",
		"HYSTERESIS_DOWNWARD_MULTIPLIER":   "1",
		"HYSTERESIS_UPWARD_MULTIPLIER":     "5",
		"MIN_DEPOSIT_AMOUNT":               "1000000000",
		"MAX_EFFECTIVE_BALANCE":            "32000000000",
		"EFFECTIVE_BALANCE_INCREMENT":      "1000000000",
		"MIN_ATTESTATION_INCLUSION_DELAY":  "1",
		"SLOTS_PER_EPOCH":                  u(slotsPerEpoch),
		"MIN_SEED_LOOKAHEAD":               "1",
		"MAX_SEED_LOOKAHEAD":               "4",
		"EPOCHS_PER_ETH1_VOTING_PERIOD":    "4",
		"SLOTS_PER_HISTORICAL_ROOT":        "64",
		"MIN_EPOCHS_TO_INACTIVITY_PENALTY": "4",
		"EPOCHS_PER_HISTORICAL_VECTOR":     "64",
		"EPOCHS_PER_SLASHINGS_VECTOR":      "64",
		"HISTORICAL_ROOTS_LIMIT":           "16777216",
		"VALIDATOR_REGISTRY_LIMIT":         "1099511627776",
		"BASE_REWARD_FACTOR":               "64",
		"WHISTLEBLOWER_REWARD_QUOTIENT":    "512",
		"PROPOSER_REWARD_QUOTIENT":         "8",
		"INACTIVITY_PENALTY_QUOTIENT":      "33554432",
		"MIN_SLASHING_PENALTY_QUOTIENT":    "64",
		"PROPORTIONAL_SLASHING_MULTIPLIER": "2",
		"MAX_PROPOSER_SLASHINGS":           "16",
		"MAX_ATTESTER_SLASHINGS":           "2",
		"MAX_ATTESTATIONS":                 "128",
		"MAX_DEPOSITS":                     "16",
		"MAX_VOLUNTARY_EXITS":              "16",

		"INACTIVITY_PENALTY_QUOTIENT_ALTAIR":      "50331648",
		"MIN_SLASHING_PENALTY_QUOTIENT_ALTAIR":    "64",
		"PROPORTIONAL_SLASHING_MULTIPLIER_ALTAIR": "2",
		"SYNC_COMMITTEE_SIZE":                     "32",
		"EPOCHS_PER_SYNC_COMMITTEE_PERIOD":        "8",
		"MIN_SYNC_COMMITTEE_PARTICIPANTS":         "1",
		"UPDATE_TIMEOUT":                          "64",

		"INACTIVITY_PENALTY_QUOTIENT_BELLATRIX":      "16777216",
		"MIN_SLASHING_PENALTY_QUOTIENT_BELLATRIX":    "32",
		"PROPORTIONAL_SLASHING_MULTIPLIER_BELLATRIX": "3",
		"MAX_BYTES_PER_TRANSACTION":                  "1073741824",
		"MAX_TRANSACTIONS_PER_PAYLOAD":               "1048576",
		"BYTES_PER_LOGS_BLOOM":                       "256",
		"MAX_EXTRA_DATA_BYTES":                       "32",

		"MAX_BLS_TO_EXECUTION_CHANGES":         "16",
		"MAX_WITHDRAWALS_PER_PAYLOAD":          "4",
		"MAX_VALIDATORS_PER_WITHDRAWALS_SWEEP": "16",

		"MAX_BLOB_COMMITMENTS_PER_BLOCK":       "32",
		"KZG_COMMITMENT_INCLUSION_PROOF_DEPTH": "10",
		"FIELD_ELEMENTS_PER_BLOB":              "4096",

		"MIN_ACTIVATION_BALANCE":                     "32000000000",
		"MAX_EFFECTIVE_BALANCE_ELECTRA":              "2048000000000",
		"MIN_SLASHING_PENALTY_QUOTIENT_ELECTRA":      "4096",
		"WHISTLEBLOWER_REWARD_QUOTIENT_ELECTRA":      "4096",
		"PENDING_DEPOSITS_LIMIT":                     "134217728",
		"PENDING_PARTIAL_WITHDRAWALS_LIMIT":          "64",
		"PENDING_CONSOLIDATIONS_LIMIT":               "64",
		"MAX_ATTESTER_SLASHINGS_ELECTRA":             "1",
		"MAX_ATTESTATIONS_ELECTRA":                   "8",
		"MAX_DEPOSIT_REQUESTS_PER_PAYLOAD":           "4",
		"MAX_WITHDRAWAL_REQUESTS_PER_PAYLOAD":        "2",
		"MAX_CONSOLIDATION_REQUESTS_PER_PAYLOAD":     "2",
		"MAX_PENDING_PARTIALS_PER_WITHDRAWALS_SWEEP": "2",
		"MAX_PENDING_DEPOSITS_PER_EPOCH":             "16",

		"KZG_COMMITMENTS_INCLUSION_PROOF_DEPTH": "4",
		"FIELD_ELEMENTS_PER_CELL":               "64",
		"FIELD_ELEMENTS_PER_EXT_BLOB":           "8192",
		"CELLS_PER_EXT_BLOB":                    "128",
		"NUMBER_OF_COLUMNS":                     "128",

		"DOMAIN_BEACON_PROPOSER":                "0x00000000",
		"DOMAIN_BEACON_ATTESTER":                "0x01000000",
		"DOMAIN_RANDAO":                         "0x02000000",
		"DOMAIN_DEPOSIT":                        "0x03000000",
		"DOMAIN_VOLUNTARY_EXIT":                 "0x04000000",
		"DOMAIN_SELECTION_PROOF":                "0x05000000",
		"DOMAIN_AGGREGATE_AND_PROOF":            "0x06000000",
		"DOMAIN_SYNC_COMMITTEE":                 "0x07000000",
		"DOMAIN_SYNC_COMMITTEE_SELECTION_PROOF": "0x08000000",
		"DOMAIN_CONTRIBUTION_AND_PROOF":         "0x09000000",
		"DOMAIN_BLS_TO_EXECUTION_CHANGE":        "0x0a000000",
		"DOMAIN_APPLICATION_MASK":               "0x00000001",
	}

	// parse exactly the way dora does (clients/consensus/clientlogic.go + indexer.go)
	parsed := utils.ParseSpecMap(values)
	cs := &consensus.ChainSpec{}
	if err := cs.ParseAdditive(parsed); err != nil {
		return nil, fmt.Errorf("parse spec: %w", err)
	}
	staticSpec := map[string]any{}
	specYaml, err := yaml.Marshal(cs)
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(specYaml, &staticSpec); err != nil {
		return nil, err
	}
	return &Spec{
		Values:        values,
		Chain:         cs,
		DynSsz:        dynssz.NewDynSsz(staticSpec),
		SlotsPerEpoch: slotsPerEpoch,
	}, nil
}
