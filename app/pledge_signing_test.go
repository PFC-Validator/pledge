package app_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	msgv1 "cosmossdk.io/api/cosmos/msg/v1"
	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	protov2 "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/params"
)

// maxAminoName is the longest message name that a Ledger can sign.
const maxAminoName = 39

// filler gives every field of a message a value. Each oneof takes the choice
// with the number pick, and says how many there are.
type filler struct {
	t       *testing.T
	count   int64
	pick    int
	choices int
}

func (f *filler) fill(v reflect.Value, path string) {
	f.count++
	switch v.Type() {
	case reflect.TypeFor[math.Int]():
		v.Set(reflect.ValueOf(math.NewInt(1_000_000 + f.count)))
		return
	case reflect.TypeFor[math.LegacyDec]():
		v.Set(reflect.ValueOf(math.LegacyNewDecWithPrec(f.count, 3)))
		return
	}
	switch v.Kind() {
	case reflect.String:
		// JSON encoders differ in how they escape these.
		v.SetString(fmt.Sprintf(`text %d <&> "é"`, f.count))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int32, reflect.Int64:
		// An enum has to have a known value.
		if v.Type().PkgPath() != "" {
			v.SetInt(1)
			return
		}
		v.SetInt(f.count)
	case reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(f.count))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		f.fill(v.Elem(), path)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte{0, 0xff, byte(f.count)})
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		for i := range v.Len() {
			f.fill(v.Index(i), path)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			field, name := v.Field(i), path+"."+v.Type().Field(i).Name
			if field.Kind() != reflect.Interface {
				f.fill(field, name)
				continue
			}
			oneof, ok := v.Addr().Interface().(interface{ XXX_OneofWrappers() []any })
			require.True(f.t, ok, "the test cannot fill %s", name)
			options := slices.DeleteFunc(oneof.XXX_OneofWrappers(), func(o any) bool { return !reflect.TypeOf(o).Implements(field.Type()) })
			f.choices = max(f.choices, len(options))
			choice := reflect.New(reflect.TypeOf(options[f.pick%len(options)]).Elem())
			f.fill(choice.Elem(), name)
			field.Set(choice)
		}
	default:
		require.Fail(f.t, "the test cannot fill a field", "%s is %s", path, v.Type())
	}
}

// pledgeMessages are the requests of every Msg service in the pledge packages,
// whether their modules registered them or not.
func pledgeMessages(t *testing.T) (names []string) {
	proto.HybridResolver.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(file.Package()), "pledge.") {
			return true
		}
		for i := range file.Services().Len() {
			service := file.Services().Get(i)
			for j := range service.Methods().Len() {
				if service.Name() == "Msg" {
					names = append(names, string(service.Methods().Get(j).Input().FullName()))
				}
			}
		}
		return true
	})
	slices.Sort(names)
	require.NotEmpty(t, names)
	return names
}

// Whatever an account can sign with a software key it can also sign with a
// Ledger, which knows amino JSON only.
func TestEveryPledgeMessageSignsInEveryMode(t *testing.T) {
	d := newDesk(t, deskChain)
	encoding := app.MakeEncodingConfig()
	names := pledgeMessages(t)
	registered := map[string]bool{}
	for _, url := range encoding.InterfaceRegistry.ListImplementations(sdk.MsgInterfaceProtoName) {
		if strings.HasPrefix(url, "/pledge.") {
			registered[url[1:]] = true
		}
	}
	require.Len(t, registered, len(names), "a message is registered without a service, or the other way round")

	var legacy strings.Builder
	require.NoError(t, encoding.Amino.Amino.PrintTypes(&legacy))
	aminoNames := map[string]string{}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			require.True(t, registered[name], "the message is not registered")
			for pick, choices := 0, 1; pick < choices; pick++ {
				full := newMessage(t, name)
				f := &filler{t: t, pick: pick}
				f.fill(reflect.ValueOf(full).Elem(), name)
				choices = max(choices, f.choices)
				d.signs(t, encoding, full, legacy.String(), aminoNames)
			}
			// A field that is left out must not stop a signature either.
			d.signs(t, encoding, newMessage(t, name), legacy.String(), aminoNames)
		})
	}
}

func newMessage(t *testing.T, name string) sdk.Msg {
	t.Helper()
	typ := proto.MessageType(name)
	require.NotNil(t, typ)
	return reflect.New(typ.Elem()).Interface().(sdk.Msg)
}

// signers puts another account into each field that names a signer.
func (d *desk) signers(t *testing.T, msg sdk.Msg) {
	t.Helper()
	desc, err := proto.HybridResolver.FindDescriptorByName(protoreflect.FullName(proto.MessageName(msg)))
	require.NoError(t, err)
	fields := protov2.GetExtension(desc.Options(), msgv1.E_Signer).([]string)
	require.NotEmpty(t, fields)
	accounts := []string{"funder", "supplier", "servicer", "buyer"}
	require.LessOrEqual(t, len(fields), len(accounts))
	v := reflect.ValueOf(msg).Elem()
	for i := range v.NumField() {
		tag := v.Type().Field(i).Tag.Get("protobuf")
		for j, field := range fields {
			if slices.Contains(strings.Split(tag, ","), "name="+field) {
				v.Field(i).SetString(d.address(accounts[j]))
			}
		}
	}
}

// signs signs a message in both modes and runs the chain's whole ante handler
// on what arrives there.
func (d *desk) signs(t *testing.T, encoding params.EncodingConfig, msg sdk.Msg, legacy string, aminoNames map[string]string) {
	t.Helper()
	d.signers(t, msg)
	for _, mode := range []signing.SignMode{signing.SignMode_SIGN_MODE_DIRECT, signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON} {
		raw, documents := d.sign(t, encoding, msg, mode)
		if mode == signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON {
			var doc struct {
				Msgs []struct {
					Type  string          `json:"type"`
					Value json.RawMessage `json:"value"`
				} `json:"msgs"`
			}
			require.NoError(t, json.Unmarshal(documents[0], &doc))
			require.Len(t, doc.Msgs, 1)
			amino, name := doc.Msgs[0].Type, proto.MessageName(msg)
			_, short, _ := strings.Cut(strings.TrimPrefix(name, "pledge."), ".v1.")
			require.Contains(t, legacy, "| "+short+" | "+amino+" |", "the legacy codec has another name for it")
			require.LessOrEqual(t, len(amino), maxAminoName, amino)
			if other, ok := aminoNames[amino]; ok {
				require.Equal(t, other, name, "two messages are called %s", amino)
			}
			aminoNames[amino] = name
			var parsed any
			require.NoError(t, json.Unmarshal(documents[0], &parsed))
			sorted, err := json.Marshal(parsed)
			require.NoError(t, err)
			require.Equal(t, string(sorted), string(documents[0]), "a Ledger refuses fields out of order")
		}
		require.NoError(t, d.ante(t, encoding, raw), "%s", mode)
		// The last byte of the transaction belongs to its last signature.
		raw[len(raw)-1] ^= 1
		require.ErrorIs(t, d.ante(t, encoding, raw), sdkerrors.ErrUnauthorized, "%s", mode)
	}
}

// ante decodes a transaction and runs the chain's ante handler on it.
func (d *desk) ante(t *testing.T, encoding params.EncodingConfig, raw []byte) error {
	t.Helper()
	decoded, err := encoding.TxConfig.TxDecoder()(raw)
	require.NoError(t, err)
	ctx, _ := d.ctx().WithTxBytes(raw).CacheContext()
	_, err = d.AnteHandler()(ctx, decoded, false)
	return err
}

// sign returns an encoded transaction and what each signer signed.
func (d *desk) sign(t *testing.T, encoding params.EncodingConfig, msg sdk.Msg, mode signing.SignMode) (raw []byte, documents [][]byte) {
	t.Helper()
	builder := encoding.TxConfig.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msg))
	builder.SetGasLimit(10_000_000)
	signers, err := builder.GetTx().GetSigners()
	require.NoError(t, err)
	keys := make([]*secp256k1.PrivKey, len(signers))
	signatures := make([]signing.SignatureV2, len(signers))
	accounts := make([]sdk.AccountI, len(signers))
	for i, signer := range signers {
		for name, key := range d.keys {
			if d.addr(name).Equals(sdk.AccAddress(signer)) {
				keys[i] = key
			}
		}
		require.NotNil(t, keys[i])
		accounts[i] = d.Keepers.AccountKeeper.GetAccount(d.ctx(), signer)
		signatures[i] = signing.SignatureV2{PubKey: keys[i].PubKey(), Data: &signing.SingleSignatureData{SignMode: mode}, Sequence: accounts[i].GetSequence()}
	}
	require.NoError(t, builder.SetSignatures(signatures...))
	for i, key := range keys {
		document, err := authsigning.GetSignBytesAdapter(t.Context(), encoding.TxConfig.SignModeHandler(), mode, authsigning.SignerData{
			Address: accounts[i].GetAddress().String(), ChainID: d.chainID, AccountNumber: accounts[i].GetAccountNumber(), Sequence: accounts[i].GetSequence(), PubKey: key.PubKey(),
		}, builder.GetTx())
		require.NoError(t, err, "%s", mode)
		signature, err := key.Sign(document)
		require.NoError(t, err)
		signatures[i].Data = &signing.SingleSignatureData{SignMode: mode, Signature: signature}
		documents = append(documents, document)
	}
	require.NoError(t, builder.SetSignatures(signatures...))
	raw, err = encoding.TxConfig.TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return raw, documents
}
