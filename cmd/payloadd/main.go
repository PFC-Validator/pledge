// Command payloadd holds the payloads of restricted topics, whose chain
// entries carry only a commitment, and serves them to the topic's readers.
// Put it behind a TLS proxy: payloads leave it in clear.
package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/terra-money/core/v2/app/config"
	"github.com/terra-money/core/v2/x/topics/types"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8090", "address to serve on")
	node := flag.String("node", "127.0.0.1:9090", "gRPC address of a node you trust to report topic rules")
	nodeTLS := flag.Bool("node-tls", false, "use TLS to the node")
	chainID := flag.String("chain-id", "", "chain ID that requests are signed for")
	dir := flag.String("dir", "", "directory for the payloads")
	keyFile := flag.String("key-file", "", "file with a 32-byte key in hex that encrypts stored payloads")
	plain := flag.Bool("plain", false, "store payloads unencrypted")
	retain := flag.Duration("retain", 0, "how long to keep a payload, such as 720h (0 keeps it for ever)")
	maxBytes := flag.Int64("max-bytes", 1<<20, "largest upload request")
	flag.Parse()
	if *chainID == "" || *dir == "" || *retain < 0 {
		return errors.New("-chain-id and -dir are required and -retain cannot be negative")
	}
	if (*keyFile == "") != *plain {
		return errors.New("choose either -key-file or -plain")
	}
	var aead cipher.AEAD
	if *keyFile != "" {
		var err error
		if aead, err = loadKey(*keyFile); err != nil {
			return err
		}
	}
	sdk.GetConfig().SetBech32PrefixForAccount(config.AccountAddressPrefix, config.AccountAddressPrefix+"pub")

	transport := insecure.NewCredentials()
	if *nodeTLS {
		transport = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := grpc.NewClient(*node, grpc.WithTransportCredentials(transport))
	if err != nil {
		return err
	}
	defer conn.Close()

	payloads := &store{dir: *dir, aead: aead, retain: *retain, now: time.Now}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	if err := payloads.sweep(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		for tick := time.Tick(time.Hour); ; {
			select {
			case <-ctx.Done():
				return
			case <-tick:
				if err := payloads.sweep(); err != nil {
					log.Printf("retention sweep: %v", err)
				}
			}
		}
	}()

	s := &server{chainID: *chainID, policy: chainPolicy{types.NewQueryClient(conn)}, store: payloads, maxBytes: *maxBytes, now: time.Now}
	web := &http.Server{Addr: *listen, Handler: s.handler(), ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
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

func loadKey(path string) (cipher.AEAD, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("%s must hold 32 bytes in hex", path)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
