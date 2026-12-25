// Command x402-local is an example of a service that sells an HTTP resource
// for a payment on a local Pledge chain, of a facilitator that brings payments
// there, and of a client that pays.
//
//	x402-local facilitator   settle payments and pay their gas
//	x402-local service       sell GET /report
//	x402-local pay           request a URL and pay for it
//	x402-local receipt       prove a payment with a light client
//
// The report it sells is a sample. Everything listens on loopback unless told
// otherwise. Keys are files with a secp256k1 key in hex, unencrypted, for test
// accounts only.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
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

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cometbft/cometbft/light"
	lightdb "github.com/cometbft/cometbft/light/store/db"
	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/terra-money/core/v2/app/config"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/receipt"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/payments/x402"
)

const (
	blockWait = 15 * time.Second
	blockPoll = 250 * time.Millisecond
)

func main() {
	sdk.GetConfig().SetBech32PrefixForAccount(config.AccountAddressPrefix, config.AccountAddressPrefix+"pub")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	commands := map[string]func(context.Context, []string) error{"facilitator": facilitator, "service": service, "pay": pay, "receipt": prove}
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, "usage: x402-local facilitator|service|pay|receipt [flags]")
		os.Exit(2)
	}
	if err := commands[os.Args[1]](ctx, os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// required fails for the first flag that was left empty.
func required(set *flag.FlagSet, names ...string) error {
	for _, n := range names {
		if set.Lookup(n).Value.String() == "" {
			return fmt.Errorf("-%s is required", n)
		}
	}
	return nil
}

func loadKey(path string) (*secp256k1.PrivKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != secp256k1.PrivKeySize {
		return nil, fmt.Errorf("%s must hold %d bytes in hex", path, secp256k1.PrivKeySize)
	}
	return &secp256k1.PrivKey{Key: key}, nil
}

func connect(address, chainID string) (*x402.Node, error) {
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.ForceCodec(x402.Codec())))
	if err != nil {
		return nil, err
	}
	return x402.NewNode(conn, chainID), nil
}

func serve(ctx context.Context, address string, h http.Handler) error {
	web := &http.Server{Addr: address, Handler: h, ReadTimeout: 30 * time.Second, WriteTimeout: 5 * time.Minute}
	go func() {
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = web.Shutdown(grace)
	}()
	log.Printf("serving on %s", address)
	if err := web.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func facilitator(ctx context.Context, args []string) error {
	set := flag.NewFlagSet("facilitator", flag.ExitOnError)
	listen := set.String("listen", "127.0.0.1:8402", "address to serve on")
	address := set.String("node", "127.0.0.1:9090", "gRPC address of a node")
	chainID := set.String("chain-id", "", "chain ID")
	keyFile := set.String("key-file", "", "key of the account that pays the gas")
	fees := set.String("fees", "", "fee of one settlement")
	gas := set.Uint64("gas", 1_000_000, "gas limit of one settlement")
	_ = set.Parse(args)
	if err := required(set, "chain-id", "key-file"); err != nil {
		return err
	}
	node, err := connect(*address, *chainID)
	if err != nil {
		return err
	}
	if node.Key, err = loadKey(*keyFile); err != nil {
		return err
	}
	if node.Fee, err = sdk.ParseCoinsNormalized(*fees); err != nil {
		return err
	}
	node.Gas = *gas
	f := &x402.Facilitator{ChainID: *chainID, Chain: node, Wait: blockWait, Poll: blockPoll}
	return serve(ctx, *listen, f.Handler())
}

func service(ctx context.Context, args []string) error {
	set := flag.NewFlagSet("service", flag.ExitOnError)
	listen := set.String("listen", "127.0.0.1:8403", "address to serve on")
	base := set.String("url", "http://127.0.0.1:8403", "how clients reach the service")
	address := set.String("node", "127.0.0.1:9090", "gRPC address of a node you trust to report receipts")
	chainID := set.String("chain-id", "", "chain ID")
	payee := set.String("payee", "", "account that is paid")
	keyFile := set.String("offer-key-file", "", "key that signs offers, which the payee registered on the chain")
	price := set.String("price", "", "price of the report, such as 10utestusd")
	name := set.String("intent-type", "", "registered intent type for handler payments.settle")
	version := set.Uint("intent-version", 1, "version of the intent type")
	facilitators := set.String("facilitators", "http://127.0.0.1:8402", "URLs of facilitators in the order to try, separated by commas")
	dir := set.String("dir", "", "directory that keeps the results")
	_ = set.Parse(args)
	if err := required(set, "chain-id", "payee", "offer-key-file", "price", "intent-type", "dir"); err != nil {
		return err
	}
	node, err := connect(*address, *chainID)
	if err != nil {
		return err
	}
	key, err := loadKey(*keyFile)
	if err != nil {
		return err
	}
	coin, err := sdk.ParseCoinNormalized(*price)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}
	s := &x402.Service{
		ChainID: *chainID, BaseURL: strings.TrimSuffix(*base, "/"), Payee: *payee, Key: key, Price: coin,
		Intent: intents.IntentType{Name: *name, Version: uint32(*version)}, OfferFor: 5 * time.Minute,
		Chain: node, Wait: blockWait, Poll: blockPoll, Results: x402.Results{Dir: *dir}, Resource: http.HandlerFunc(sampleReport), Now: time.Now,
	}
	for url := range strings.SplitSeq(*facilitators, ",") {
		s.Facilitators = append(s.Facilitators, x402.Remote{URL: strings.TrimSuffix(url, "/")})
	}
	if err := s.Check(ctx, node); err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /report", s)
	return serve(ctx, *listen, mux)
}

func sampleReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"report": "sample data, not a real report", "charge_id": x402.ChargeID(r.Context())})
}

func pay(ctx context.Context, args []string) error {
	set := flag.NewFlagSet("pay", flag.ExitOnError)
	url := set.String("url", "http://127.0.0.1:8403/report", "what to request")
	chainID := set.String("chain-id", "", "chain ID")
	keyFile := set.String("key-file", "", "key of the payer")
	vault := set.String("vault", "", "vault that pays")
	reservation := set.String("reservation", "", "reservation for the payee in the vault")
	limit := set.String("max", "", "highest price to pay, such as 10utestusd")
	idempotency := set.String("idempotency-key", "", "secret name of this purchase, at least 16 characters: use it again to get the same result without paying again")
	_ = set.Parse(args)
	if err := required(set, "chain-id", "key-file", "vault", "reservation", "max", "idempotency-key"); err != nil {
		return err
	}
	key, err := loadKey(*keyFile)
	if err != nil {
		return err
	}
	most, err := sdk.ParseCoinNormalized(*limit)
	if err != nil {
		return err
	}
	c := &x402.Client{ChainID: *chainID, Key: key, Vault: *vault, Reservation: *reservation, Max: most, Attempts: 5, Now: time.Now}
	res, err := c.Do(ctx, http.MethodGet, *url, nil, *idempotency)
	if err != nil {
		return err
	}
	if res.Settlement != nil {
		b, err := json.Marshal(res.Settlement)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "settlement: %s\n", b)
	}
	if _, err := os.Stdout.Write(res.Body); err != nil {
		return err
	}
	if res.Status != http.StatusOK {
		return fmt.Errorf("the service answered %d", res.Status)
	}
	return nil
}

// prove reads a receipt from a node that need not be trusted. Only the block
// that -trust-height and -trust-hash name is, from which a light client
// follows the validators.
func prove(ctx context.Context, args []string) error {
	set := flag.NewFlagSet("receipt", flag.ExitOnError)
	address := set.String("rpc", "http://127.0.0.1:26657", "RPC address of any node")
	witness := set.String("witness", "", "RPC address of another node, to detect a fork (default: the same)")
	chainID := set.String("chain-id", "", "chain ID")
	payee := set.String("payee", "", "account that was paid")
	charge := set.String("charge-id", "", "charge that was paid")
	trustHeight := set.Int64("trust-height", 1, "height of a block you trust")
	trustHash := set.String("trust-hash", "", "its hash in hex, from a source you trust")
	period := set.Duration("trust-period", 168*time.Hour, "how long validators can be punished for a false signature")
	_ = set.Parse(args)
	if err := required(set, "chain-id", "payee", "charge-id", "trust-hash"); err != nil {
		return err
	}
	if *witness == "" {
		*witness = *address
	}
	hash, err := hex.DecodeString(*trustHash)
	if err != nil {
		return err
	}
	node, err := rpchttp.New(*address, "/websocket")
	if err != nil {
		return err
	}
	// The header after the newest state does not exist yet.
	status, err := node.Status(ctx)
	if err != nil {
		return err
	}
	proof, err := receipt.Fetch(ctx, node, *payee, *charge, status.SyncInfo.LatestBlockHeight-1)
	if err != nil {
		return err
	}
	client, err := light.NewHTTPClient(ctx, *chainID, light.TrustOptions{Period: *period, Height: *trustHeight, Hash: hash},
		*address, []string{*witness}, lightdb.New(dbm.NewMemDB(), *chainID))
	if err != nil {
		return err
	}
	payment, err := proof.Check(ctx, client, time.Now())
	if err != nil {
		return err
	}
	return show(payment)
}

func show(p types.Payment) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(map[string]any{
		"proven": true, "charge_id": p.Charge.Id, "payer": p.Payer, "payee": p.Charge.Payee, "amount": p.Charge.Amount.String() + p.Charge.Denom,
		"resource_hash": hex.EncodeToString(p.Charge.ResourceHash), "authorization": p.Authorization, "height": p.Effect.Height, "transaction": p.Effect.TxHash,
	})
}
