// Command rfqrelay passes encrypted requests for quotes and their answers
// between a taker and its solvers. It holds them in memory and keeps no log of
// them. Put it behind a TLS proxy that limits each client.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/app/config"
	"github.com/terra-money/core/v2/x/marketprivacy/rfq"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8092", "address to serve on")
	chainID := flag.String("chain-id", "", "chain ID that messages are signed for")
	flag.Parse()
	if *chainID == "" {
		return errors.New("-chain-id is required")
	}
	sdk.GetConfig().SetBech32PrefixForAccount(config.AccountAddressPrefix, config.AccountAddressPrefix+"pub")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	web := &http.Server{
		Addr: *listen, Handler: rfq.NewRelay(*chainID, time.Now).Handler(),
		ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	go func() {
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = web.Shutdown(grace)
	}()
	log.Printf("serving on %s", *listen)
	if err := web.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
