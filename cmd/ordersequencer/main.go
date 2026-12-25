// Command ordersequencer runs one member of the committee that puts a market's
// signed orders in sequence.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/terra-money/core/v2/app/config"
	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/cmd/ordersequencer/replica"
)

const usage = `ordersequencer init  -home DIR -name NAME -peer HOST:PORT -service HOST:PORT
	makes this member's keys and prints its entry for the network file
ordersequencer start -home DIR -network FILE -committee FILE -node HOST:PORT
	joins the other members of the network`

func main() {
	sdk.GetConfig().SetBech32PrefixForAccount(config.AccountAddressPrefix, config.AccountAddressPrefix+"pub")
	run := map[string]func([]string) error{"init": initialise, "start": start}
	if len(os.Args) < 2 || run[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run[os.Args[1]](os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func initialise(args []string) error {
	f := flag.NewFlagSet("init", flag.ContinueOnError)
	home := f.String("home", "", "directory of this member")
	name := f.String("name", "", "name for the logs")
	peer := f.String("peer", "", "address at which the other members reach this one for consensus")
	service := f.String("service", "", "address at which gateways and members reach the gRPC service")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *home == "" || *name == "" || *peer == "" || *service == "" {
		return errors.New(usage)
	}
	m, err := replica.Init(*home, *name, *peer, *service)
	if err != nil {
		return err
	}
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	return out.Encode(m)
}

func start(args []string) error {
	f := flag.NewFlagSet("start", flag.ContinueOnError)
	var o replica.Options
	f.StringVar(&o.Home, "home", "", "directory of this member")
	network := f.String("network", "", "JSON file that all members of the epoch share")
	committee := f.String("committee", "", "JSON file of the registered committee")
	f.StringVar(&o.Peer, "listen-peer", "0.0.0.0:26656", "address to listen on for consensus")
	f.StringVar(&o.Service, "listen-service", "0.0.0.0:9095", "address to listen on for gRPC")
	f.DurationVar(&o.Commit, "commit", 200*time.Millisecond, "least time between two batches")
	target := f.String("node", "", "gRPC address of a node of the chain that you trust. It says which orders the chain would take")
	nodeTLS := f.Bool("node-tls", false, "use TLS to the node")
	f.BoolVar(&o.Verbose, "verbose", false, "log what CometBFT does")
	cert := f.String("tls-cert", "", "certificate file for the gRPC service. With it, the other members need TLS too")
	key := f.String("tls-key", "", "key file of the certificate")
	if err := f.Parse(args); err != nil {
		return err
	}
	if o.Home == "" || *network == "" || *committee == "" || *target == "" || (*cert == "") != (*key == "") {
		return errors.New(usage)
	}
	var err error
	if o.Network, o.Committee, err = replica.Load(*network, *committee); err != nil {
		return err
	}
	o.Client = []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	if *cert != "" {
		server, err := credentials.NewServerTLSFromFile(*cert, *key)
		if err != nil {
			return err
		}
		o.Server = []grpc.ServerOption{grpc.Creds(server)}
		o.Client = []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12}))}
	}
	secure := insecure.NewCredentials()
	if *nodeTLS {
		secure = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	// gRPC's own encoding panics on a message with a math.Int.
	conn, err := grpc.NewClient(*target, grpc.WithTransportCredentials(secure), grpc.WithDefaultCallOptions(grpc.ForceCodec(entry.Codec.GRPCCodec())))
	if err != nil {
		return err
	}
	defer conn.Close()
	o.Check = admission.New(conn, nil).Check
	secret, err := replica.LoadKey(o.Home)
	if err != nil {
		return err
	}
	r, err := replica.Start(o, secret)
	if err != nil {
		return err
	}
	defer r.Stop()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	return nil
}
