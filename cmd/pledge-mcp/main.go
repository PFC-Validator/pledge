// Command pledge-mcp gives MCP clients the intent, topic and mandate
// interfaces of a Pledge node, over standard input and output.
//
// It holds no key and has no authority. A write is a transaction that the
// client's own wallet signed, which this program checks and passes on. The
// chain applies the same rules to it as to any other, and nothing this program
// answers is a receipt: read the committed result with get_result.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/terra-money/core/v2/app/config"
)

// callTimeout bounds one tool call.
const callTimeout = 30 * time.Second

func main() {
	if err := run(); err != nil {
		// Standard output carries only protocol messages.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	node := flag.String("node", "127.0.0.1:9090", "gRPC address of a node")
	nodeTLS := flag.Bool("node-tls", false, "use TLS to the node")
	chainID := flag.String("chain-id", "", "chain ID that transactions are signed for")
	flag.Parse()
	if *chainID == "" {
		return errors.New("-chain-id is required")
	}
	sdk.GetConfig().SetBech32PrefixForAccount(config.AccountAddressPrefix, config.AccountAddressPrefix+"pub")

	transport := insecure.NewCredentials()
	if *nodeTLS {
		transport = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := dial(*node, grpc.WithTransportCredentials(transport))
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := checkChain(ctx, conn, *chainID); err != nil {
		return err
	}
	// A read of standard input cannot be interrupted, so a signal ends the
	// program without waiting for it.
	done := make(chan error, 1)
	go func() { done <- newServer(newRelay(conn, *chainID)).serve(ctx, os.Stdin, os.Stdout) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

// checkChain refuses a node of another chain, whose answers would mislead.
func checkChain(ctx context.Context, conn grpc.ClientConnInterface, chainID string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := cmtservice.NewServiceClient(conn).GetNodeInfo(ctx, &cmtservice.GetNodeInfoRequest{})
	if err != nil {
		return fmt.Errorf("cannot reach the node: %w", err)
	}
	if got := res.GetDefaultNodeInfo().GetNetwork(); got != chainID {
		return fmt.Errorf("the node is on chain %q, not %q", got, chainID)
	}
	return nil
}
