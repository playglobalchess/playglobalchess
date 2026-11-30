package main

// outage.go: GS-9 build step 5 for the dev server. With -outage-credit the
// server runs a service.Node (the lease and gap record), hands it to the
// transport, and starts listening only after the node has read the lease. The
// credit itself (the switch) stays off until -outage-enable seeds enabled_at_ms.
// Without -outage-credit nothing here runs and behaviour is unchanged.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/transport"
)

// liveGamesEmpty reports whether every live_games shard reads empty.
func liveGamesEmpty(store game.EventStore, shards int) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		ix, ok := store.(game.IndexedStore)
		if !ok {
			return false, errors.New("the store has no live-game index")
		}
		for sh := 0; sh < shards; sh++ {
			rows, err := ix.LiveGames(ctx, sh)
			if err != nil {
				return false, err
			}
			if len(rows) > 0 {
				return false, nil
			}
		}
		return true, nil
	}
}

// startOutage builds the node, gives it to the server and runs it. It returns
// once the node has loaded the lease (the server may then listen), or an error
// when that does not happen within loadWait. onSuperseded runs when a newer
// process holds the lease: the caller must stop serving.
func startOutage(ctx context.Context, srv *transport.Server, store game.EventStore, cluster, nodeID string,
	shards int, enable bool, loadWait time.Duration, cfg service.Config, onSuperseded func(),
) (*service.Node, error) {
	ls, ok := store.(game.LeaseStore)
	if !ok {
		return nil, errors.New("the store has no lease")
	}
	cfg.Cluster, cfg.NodeID, cfg.Store = cluster, nodeID, ls
	cfg.LiveGamesEmpty = liveGamesEmpty(store, shards)
	if cfg.Alarm == nil {
		cfg.Alarm = func(kind, detail string) { log.Printf("outage-credit ALARM %s: %s", kind, detail) }
	}
	node, err := service.New(cfg)
	if err != nil {
		return nil, err
	}
	srv.SetService(node)
	go func() {
		err := node.Run(ctx)
		if errors.Is(err, service.ErrSuperseded) {
			log.Printf("outage-credit: %v", err)
			onSuperseded()
			return
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("outage-credit: node stopped: %v", err)
		}
	}()
	deadline := time.After(loadWait)
	for !node.Snapshot().Loaded {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline:
			return nil, fmt.Errorf("the node did not load the lease within %s (see the alarms above)", loadWait)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if enable {
		if err := ls.SetLeaseEnabled(ctx, cluster, time.Now().UnixMilli()); err != nil {
			return nil, fmt.Errorf("enable: %w", err)
		}
	}
	return node, nil
}
