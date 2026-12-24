package cctp_test

import (
	"encoding/hex"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/routes/cctp"
)

func key(b byte) *secp256k1.PrivateKey {
	return secp256k1.PrivKeyFromBytes(append(make([]byte, 31), b))
}

func message() cctp.Message {
	return cctp.Message{
		SourceDomain: 7, DestinationDomain: 9, Nonce: cctp.Word([]byte{1}), Sender: cctp.Word([]byte{2}), Recipient: cctp.Word([]byte{3}),
		DestinationCaller: cctp.Word([]byte{4}), MinFinality: 2000, Finality: 2001, BurnToken: cctp.Word([]byte{5}),
		MintRecipient: cctp.Word([]byte{6}), Amount: sdkmath.NewInt(100), MessageSender: cctp.Word([]byte{7}),
		MaxFee: sdkmath.NewInt(3), Fee: sdkmath.NewInt(2), ExpirationBlock: sdkmath.NewInt(11), Hook: []byte("hook"),
	}
}

func TestMessageLayout(t *testing.T) {
	b, err := message().Encode()
	require.NoError(t, err)
	require.Len(t, b, 148+228+4)
	// The offsets that Circle documents for version 2.
	for name, f := range map[string]struct {
		offset int
		want   byte
	}{
		"version": {3, 1}, "source domain": {7, 7}, "destination domain": {11, 9}, "nonce": {43, 1}, "sender": {75, 2},
		"recipient": {107, 3}, "caller": {139, 4}, "finality": {147, 0xd1}, "body version": {148 + 3, 1}, "burn token": {148 + 35, 5},
		"mint recipient": {148 + 67, 6}, "amount": {148 + 99, 100}, "message sender": {148 + 131, 7}, "max fee": {148 + 163, 3},
		"fee": {148 + 195, 2}, "expiration": {148 + 227, 11}, "hook": {148 + 228, 'h'},
	} {
		require.Equal(t, f.want, b[f.offset], name)
	}
	back, err := cctp.Decode(b)
	require.NoError(t, err)
	again, err := back.Encode()
	require.NoError(t, err)
	require.Equal(t, b, again)

	_, err = cctp.Decode(b[:148+227])
	require.Error(t, err)
	_, err = cctp.Decode(append(b, make([]byte, cctp.MaxHookLength)...))
	require.Error(t, err)
	for _, at := range []int{3, 151} {
		bad := append([]byte(nil), b...)
		bad[at] = 0
		_, err = cctp.Decode(bad)
		require.Error(t, err)
	}
	m := message()
	m.Fee = sdkmath.Int{}
	_, err = m.Encode()
	require.Error(t, err)
}

func TestAttestation(t *testing.T) {
	// The address of private key 1 is well known.
	require.Equal(t, "7e5f4552091a69125d5dfcb7b8c2659029395bdf", hex.EncodeToString(cctp.Address(key(1).PubKey())))
	require.Equal(t, "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470", hex.EncodeToString(cctp.Hash(nil)))

	b, err := message().Encode()
	require.NoError(t, err)
	attesters := [][]byte{cctp.Address(key(1).PubKey()), cctp.Address(key(2).PubKey()), cctp.Address(key(3).PubKey())}
	good := cctp.Simulate(b, key(1), key(2))
	require.NoError(t, cctp.Verify(b, good, attesters, 2))
	require.NoError(t, cctp.Verify(b, cctp.Simulate(b, key(2), key(1)), attesters, 2))

	swapped := append(append([]byte(nil), good[65:]...), good[:65]...)
	// n - s with the other recovery ID signs the same hash a second time.
	var s secp256k1.ModNScalar
	s.SetByteSlice(good[32:64])
	high := s.Negate().Bytes()
	malleated := append([]byte(nil), good...)
	copy(malleated[32:64], high[:])
	malleated[64] = 55 - malleated[64]
	compact := append([]byte(nil), good...)
	compact[64] += 4
	for name, bad := range map[string][]byte{
		"one signature": good[:65], "three": cctp.Simulate(b, key(1), key(2), key(3)), "none": nil, "out of order": swapped,
		"the same twice": append(append([]byte(nil), good[:65]...), good[:65]...), "stranger": cctp.Simulate(b, key(1), key(4)),
		"another message": cctp.Simulate(b[1:], key(1), key(2)), "high s": malleated, "recovery value": compact, "zeros": make([]byte, 130),
	} {
		require.Error(t, cctp.Verify(b, bad, attesters, 2), name)
	}
	require.Error(t, cctp.Verify(b, nil, attesters, 0))
	for i := range b {
		changed := append([]byte(nil), b...)
		changed[i] ^= 1
		require.Error(t, cctp.Verify(changed, good, attesters, 2), "byte %d", i)
	}
}
