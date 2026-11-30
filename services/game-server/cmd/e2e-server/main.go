// Command e2e-server boots the real GS-6 game-server stack with an in-memory
// matchmaking pool (no Redis) and serves the §4A WebSocket edge on a loopback
// address. It exists so an end-to-end harness — notably the web client's e2e —
// can drive the FULL real server over a real socket without standing up Redis
// or DynamoDB. It is NOT a production entrypoint: the in-memory pool and
// MemStore are single-node and non-durable, and DevAuthenticator treats the
// token verbatim as the user id. A production node wires RedisPool + the
// durable event store + a real authenticator.
//
// With -dynamodb it uses the real DynamoDB event store on a local DynamoDB
// (DynamoDB Local) instead of MemStore, creating the tables if they are
// missing, so a restart over the same endpoint keeps every game (the GS-8
// stage 1 restart check). The matchmaking pool stays in memory.
//
// Usage:
//
//	e2e-server -addr 127.0.0.1:7733 -path /ws [-dynamodb http://127.0.0.1:8000]
//
// Prints "listening <addr><path>" once ready (the harness waits for this line),
// then blocks until killed.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/playglobalchess/playglobalchess/services/game-server/internal/engine"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/game"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/matchmaking"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/service"
	ddbstore "github.com/playglobalchess/playglobalchess/services/game-server/internal/store"
	"github.com/playglobalchess/playglobalchess/services/game-server/internal/transport"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:7733", "loopback host:port to listen on")
	path := flag.String("path", "/ws", "WebSocket path")
	dynamo := flag.String("dynamodb", "", "local DynamoDB endpoint for a durable store (empty: MemStore)")
	outage := flag.Bool("outage-credit", false, "run the GS-9 service record (lease and gaps); the credit stays off unless -outage-enable")
	outageEnable := flag.Bool("outage-enable", false, "with -outage-credit: turn the credit on from now (dev only; ABORT_OUTAGE has no rollback)")
	flag.Parse()

	oracle, err := engine.New()
	if err != nil {
		log.Fatalf("e2e-server: engine.New: %v", err)
	}
	var store game.EventStore = game.NewMemStore()
	if *dynamo != "" {
		st, err := localDynamo(*dynamo)
		if err != nil {
			log.Fatalf("e2e-server: dynamodb %s: %v", *dynamo, err)
		}
		store = st
	}
	pool := matchmaking.NewMemoryPool()
	mm := matchmaking.New(pool, store, nil)
	// The live-game index (GS-8 §4.3): the same config for the opening write and
	// every ending. The incarnation is per process until GS-9 persists a counter.
	idx := game.DefaultIndexConfig("e2e-1", fmt.Sprintf("%d", time.Now().UnixNano()))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := transport.NewRegistry(ctx, store, oracle, transport.ConventionResolver{})
	srv := transport.NewServer(transport.DevAuthenticator{}, mm, reg)
	if err := srv.SetIndex(idx); err != nil {
		log.Fatalf("e2e-server: index: %v", err)
	}
	// Restart recovery (GS-8 section 4.4): start every live game in the index.
	// It runs in the background so connections are served while it works.
	var node *service.Node
	if *outage {
		// Serving starts only after the node has read the lease (GS-9 section 13,
		// step 5); until then every decision would need a proof it cannot have.
		node, err = startOutage(ctx, srv, store, "e2e", "e2e-1", idx.Shards, *outageEnable,
			time.Minute, service.Config{}, func() { log.Fatal("e2e-server: superseded, stopping") })
		if err != nil {
			log.Fatalf("e2e-server: outage credit: %v", err)
		}
	}
	go func() {
		n, skipped, failed, err := srv.AdoptLive(ctx, 32)
		log.Printf("e2e-server: adopted %d live games (%d already ended, %d failed to start): %v", n, skipped, failed, err)
		// Ready only once every live game is built (GS-9 section 4): the next
		// committed renewal then gives the node its proof.
		if node != nil && err == nil && ctx.Err() == nil {
			node.SetReady()
		}
	}()

	mux := http.NewServeMux()
	// Dev server: accept loopback dev origins. A browser reaching this through
	// the Vite dev proxy carries Origin=127.0.0.1:5173 (the dev host) while the
	// upstream Host is this server — coder/websocket's default same-origin check
	// would 403 it (and the proxy's upstream write would EPIPE). A real
	// WebSocket client (the e2e harness) sends no Origin and is unaffected. NOT
	// a production policy.
	mux.Handle(*path, srv.HTTPHandlerWithOrigins([]string{"127.0.0.1:*", "localhost:*", "[::1]:*"}))
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Announce readiness on stdout AFTER the listener is bound, so a harness can
	// wait for this exact line rather than racing the socket.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("e2e-server: listen %s: %v", *addr, err)
	}
	fmt.Printf("listening %s%s\n", *addr, *path)
	os.Stdout.Sync()

	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("e2e-server: serve: %v", err)
	}
}

// localDynamo opens the DynamoDB event store on a local endpoint, creating its
// tables first. DynamoDB Local accepts any credentials.
func localDynamo(endpoint string) (*ddbstore.Store, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion("us-east-1"),
		config.WithCredentialsProvider(aws.CredentialsProviderFunc(
			func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{AccessKeyID: "local", SecretAccessKey: "local"}, nil
			})),
	)
	if err != nil {
		return nil, err
	}
	db := dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(endpoint) })
	if err := ddbstore.EnsureTables(ctx, db); err != nil {
		return nil, err
	}
	return ddbstore.New(ctx, db)
}
