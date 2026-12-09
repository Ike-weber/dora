// Command xdpos-beacon serves the Ethereum beacon-node REST API on top of an
// XDPoS (XDC) node, so that dora can explore an XDPoS (PQ) devnet.
//
//	xdpos-beacon --rpc http://127.0.0.1:8545 --genesis genesis.json --listen :5052
package main

import (
	"context"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ethpandaops/dora/xdpos"
	"github.com/sirupsen/logrus"
)

const version = "xdpos-beacon/v0.1.0"

func main() {
	rpcURL := flag.String("rpc", "http://127.0.0.1:8545", "XDC node JSON-RPC URL(s), comma separated for failover (XDPoS namespace required, admin optional)")
	genesis := flag.String("genesis", "", "optional genesis.json (else switch block is auto-detected, epoch = 900)")
	listen := flag.String("listen", "127.0.0.1:5052", "beacon API listen address")
	dataDir := flag.String("datadir", "./xdpos-beacon-data", "directory for the validator registry")
	slotsPerEpoch := flag.Uint64("slots-per-epoch", 10, "beacon slots (rounds) per epoch; must divide the XDPoS epoch. dora loads <= 1 state per 2 s, so keep epochs >= ~5 s")
	slotSeconds := flag.Uint64("slot-seconds", 1, "seconds per slot (XDPoS minePeriod)")
	finLag := flag.Uint64("finality-lag-epochs", 3, "report beacon finality this many epochs behind the XDPoS commit (dora needs a non-finalized window)")
	replayFrom := flag.Uint64("replay-from", 0, "demo/test: present block N as head, then advance at wall-clock pace up to the real head (0 = follow the real head)")
	alignClock := flag.Bool("align-clock", true, "report a genesis time that puts the head slot at 'now' (XDPoS rounds drift from wall-clock); false = the chain's real genesis time")
	poll := flag.Duration("poll", 500*time.Millisecond, "head poll interval")
	verbose := flag.Bool("v", false, "debug logging")
	flag.Parse()

	log := logrus.New()
	if *verbose {
		log.SetLevel(logrus.DebugLevel)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var cfg *xdpos.ChainConfig
	if *genesis != "" {
		c, err := xdpos.LoadGenesisConfig(*genesis)
		if err != nil {
			log.Fatalf("genesis: %v", err)
		}
		cfg = c
	}
	if cfg != nil && cfg.Epoch > 0 && cfg.Epoch%*slotsPerEpoch != 0 {
		log.Fatalf("--slots-per-epoch %d must divide the XDPoS epoch %d", *slotsPerEpoch, cfg.Epoch)
	}

	rpc := xdpos.NewRPC(strings.Split(*rpcURL, ",")...)
	chain, err := xdpos.NewChain(ctx, rpc, cfg, *dataDir, log.WithField("module", "chain"))
	if err != nil {
		log.Fatalf("chain: %v", err)
	}
	if *replayFrom > 0 {
		chain.SetReplay(*replayFrom)
		if _, err := chain.RefreshHead(ctx); err != nil {
			log.Fatalf("replay head: %v", err)
		}
	}
	chain.SlotSeconds = *slotSeconds
	if *alignClock {
		chain.AlignClock(*slotSeconds)
	}
	spec, err := xdpos.BuildSpec(chain.Cfg.ChainID, chain.BeaconGenesisTime, *slotSeconds, *slotsPerEpoch)
	if err != nil {
		log.Fatalf("spec: %v", err)
	}
	chain.ScanRegistry(ctx)

	builder := xdpos.NewBuilder(chain, spec, log.WithField("module", "builder"))
	builder.FinalityLagEpochs = *finLag
	srv := xdpos.NewServer(builder, version, log.WithField("module", "api"))
	go srv.RunHeadPoller(ctx, *poll)

	hs := &http.Server{Addr: *listen, Handler: srv.Router(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		chain.Registry.Save()
		shutdown, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = hs.Shutdown(shutdown)
	}()
	head := chain.Head()
	log.Infof("%s: chain %d head block %d (slot %d), %d validators, beacon API on http://%s",
		version, chain.Cfg.ChainID, head.Number, head.Slot, chain.Registry.Len(), *listen)
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http: %v", err)
	}
}
