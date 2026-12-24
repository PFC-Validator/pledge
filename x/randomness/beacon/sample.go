package beacon

import (
	"encoding/binary"
	"fmt"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// SamplingRule is the only sampling algorithm so far.
const SamplingRule = 1

// HashSize is the length of an output, a commitment and a seed.
const HashSize = 32

func tagged(domain string, parts ...[]byte) []byte {
	b := append([]byte(domain), 0)
	for _, p := range parts {
		b = append(b, p...)
	}
	return pledgeway.Hash(b)
}

// Output is the beacon output of a round's group signature.
func Output(signature []byte) []byte {
	return tagged(pledgeway.RandomnessOutputDomain, signature)
}

// Seed is what one draw gets from its round's output.
func Seed(output, requestCommitment []byte) []byte {
	return tagged(pledgeway.RandomnessSeedDomain, output, requestCommitment)
}

// Sample picks size of n positions without replacement, in the order of
// drawing. It is the first size steps of a Fisher-Yates shuffle of 0..n-1:
// step i swaps position i with position i+r, where r is uniform below n-i.
//
// Word c, counted from 0, is the first 8 bytes, big-endian, of
//
//	SHA-256("pledge.randomness.v1.Sample" || 0x00 || seed || c as 8 bytes, big-endian)
//
// r is the next word modulo m = n-i. A word at or above the largest multiple of
// m that fits into 64 bits is skipped, so that every r is equally likely.
func Sample(seed []byte, n, size uint32) ([]uint32, error) {
	if len(seed) != HashSize {
		return nil, fmt.Errorf("a seed has %d bytes", HashSize)
	}
	if size > n {
		return nil, fmt.Errorf("cannot draw %d of %d", size, n)
	}
	counter := uint64(0)
	below := func(m uint64) uint64 {
		// 2^64 mod m, computed without the 65th bit.
		excess := (^uint64(0)%m + 1) % m
		for {
			w := binary.BigEndian.Uint64(tagged(pledgeway.RandomnessSampleDomain, seed, binary.BigEndian.AppendUint64(nil, counter)))
			counter++
			if w <= ^uint64(0)-excess {
				return w % m
			}
		}
	}
	positions := make([]uint32, n)
	for i := range positions {
		positions[i] = uint32(i)
	}
	for i := range size {
		j := i + uint32(below(uint64(n-i)))
		positions[i], positions[j] = positions[j], positions[i]
	}
	return positions[:size:size], nil
}
