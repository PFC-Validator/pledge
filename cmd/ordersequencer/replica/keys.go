package replica

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"
)

func checkpointKeyFile(home string) string { return filepath.Join(home, "config", "checkpoint_key") }

// LoadKey reads the key that signs checkpoints.
func LoadKey(home string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(checkpointKeyFile(home))
	if err != nil {
		return nil, err
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s does not hold a key", checkpointKeyFile(home))
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// Init makes the keys that a home directory lacks, and returns what the other
// members need to know.
func Init(home, name, peer, service string) (Member, error) {
	c, err := configure(home)
	if err != nil {
		return Member{}, err
	}
	key, err := LoadKey(home)
	if errors.Is(err, fs.ErrNotExist) {
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return Member{}, err
		}
		key, err = ed25519.NewKeyFromSeed(seed), os.WriteFile(checkpointKeyFile(home), []byte(hex.EncodeToString(seed)), 0o600)
	}
	if err != nil {
		return Member{}, err
	}
	nodeKey, err := p2p.LoadOrGenNodeKey(c.NodeKeyFile())
	if err != nil {
		return Member{}, err
	}
	validator := privval.LoadOrGenFilePV(c.PrivValidatorKeyFile(), c.PrivValidatorStateFile())
	return Member{
		Name: name, ConsensusKey: hex.EncodeToString(validator.Key.PubKey.Bytes()), CheckpointKey: hex.EncodeToString(key.Public().(ed25519.PublicKey)),
		NodeID: string(nodeKey.ID()), Peer: peer, Service: service,
	}, nil
}
