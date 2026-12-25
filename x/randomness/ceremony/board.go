package ceremony

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxMessageBytes bounds what one contributor can make the others read. The
// deals of the largest group are well below it.
const maxMessageBytes = 1 << 20

// Dir is a board in a directory that all contributors share. Whoever can
// write to it can stop a ceremony, but cannot learn a share or change the key
// unnoticed: shares are encrypted and messages are signed.
type Dir string

func (d Dir) path(phase string, index uint32) string {
	return filepath.Join(string(d), fmt.Sprintf("%s-%d.json", phase, index))
}

// Post writes a message whole or not at all, and never over another one.
func (d Dir) Post(phase string, index uint32, message []byte) error {
	f, err := os.CreateTemp(string(d), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(message)
	if err := errors.Join(err, f.Chmod(0o644), f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), d.path(phase, index))
}

func (d Dir) Read(phase string) (map[uint32][]byte, error) {
	paths, err := filepath.Glob(filepath.Join(string(d), phase+"-*.json"))
	if err != nil {
		return nil, err
	}
	out := map[uint32][]byte{}
	for _, path := range paths {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), phase+"-"), ".json")
		index, err := strconv.ParseUint(name, 10, 32)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxMessageBytes {
			continue
		}
		if out[uint32(index)], err = os.ReadFile(path); err != nil {
			return nil, err
		}
	}
	return out, nil
}
