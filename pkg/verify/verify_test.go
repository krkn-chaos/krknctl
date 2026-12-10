package verify

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	v1static "github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	in_toto "github.com/in-toto/attestation/go/v1"
	"github.com/sigstore/cosign/v3/pkg/oci/mutate"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	"github.com/sigstore/cosign/v3/pkg/oci/static"
	cosigntypes "github.com/sigstore/cosign/v3/pkg/types"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	sgsign "github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/sigstore/sigstore/pkg/signature/payload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
)

// newTestRegistry starts an in-memory OCI registry on the loopback interface.
// go-containerregistry serves loopback hosts over plain HTTP, so the production
// VerifyImage code path (which parses references without any insecure flag)
// works against it unchanged.
func newTestRegistry(t *testing.T) string {
	t.Helper()
	return newTestRegistryWithOptions(t)
}

func newTestRegistryWithReferrers(t *testing.T) string {
	t.Helper()
	return newTestRegistryWithOptions(t, registry.WithReferrersSupport(true))
}

func newTestRegistryWithOptions(t *testing.T, opts ...registry.Option) string {
	t.Helper()
	srv := httptest.NewServer(registry.New(opts...))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Host
}

// attachNewBundle signs and attaches a new-format Sigstore bundle to digest.
// The returned public key is the PEM key trusted by the verifier in tests.
func attachNewBundle(t *testing.T, digest name.Digest, content sgsign.Content, bundleContent string) []byte {
	t.Helper()
	keypair, err := sgsign.NewEphemeralKeypair(nil)
	require.NoError(t, err)
	publicKey, err := keypair.GetPublicKeyPem()
	require.NoError(t, err)
	bundle, err := sgsign.Bundle(content, keypair, sgsign.BundleOptions{})
	require.NoError(t, err)
	bundleBytes, err := protojson.Marshal(bundle)
	require.NoError(t, err)
	bundleMediaType, err := sgbundle.MediaTypeString("0.3")
	require.NoError(t, err)
	layer := v1static.NewLayer(bundleBytes, types.MediaType(bundleMediaType))
	require.NoError(t, ociremote.WriteReferrer(digest, bundleMediaType, []v1.Layer{layer}, map[string]string{
		"dev.sigstore.bundle.content": bundleContent,
	}))
	return []byte(publicKey)
}

func cyclonedxTestStatement(t *testing.T, digest name.Digest) []byte {
	t.Helper()
	statement := &in_toto.Statement{
		Type: "https://in-toto.io/Statement/v1",
		Subject: []*in_toto.ResourceDescriptor{{
			Name:   "krkn",
			Digest: map[string]string{"sha256": strings.TrimPrefix(digest.DigestStr(), "sha256:")},
		}},
		PredicateType: "https://cyclonedx.org/bom",
	}
	data, err := protojson.Marshal(statement)
	require.NoError(t, err)
	return data
}

func cosignSignTestStatement(t *testing.T, digest name.Digest) []byte {
	t.Helper()
	predicate, err := structpb.NewStruct(map[string]interface{}{})
	require.NoError(t, err)
	statement := &in_toto.Statement{
		Type: in_toto.StatementTypeUri,
		Subject: []*in_toto.ResourceDescriptor{{
			Name:   "krkn",
			Digest: map[string]string{"sha256": strings.TrimPrefix(digest.DigestStr(), "sha256:")},
		}},
		PredicateType: cosigntypes.CosignSignPredicateType,
		Predicate:     predicate,
	}
	data, err := protojson.Marshal(statement)
	require.NoError(t, err)
	return data
}

// pushRandomImage pushes a fresh random image to ref and returns its digest.
func pushRandomImage(t *testing.T, ref name.Reference) name.Digest {
	t.Helper()
	img, err := random.Image(1024, 2)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, img))
	h, err := img.Digest()
	require.NoError(t, err)
	return ref.Context().Digest(h.String())
}

// ephemeralKey generates an ECDSA P-256 signer and its PEM-encoded public key.
func ephemeralKey(t *testing.T) (signature.SignerVerifier, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	sv, err := signature.LoadECDSASignerVerifier(priv, crypto.SHA256)
	require.NoError(t, err)
	pubPEM, err := cryptoutils.MarshalPublicKeyToPEM(sv.Public())
	require.NoError(t, err)
	return sv, pubPEM
}

// signImage signs digest with sv and writes the cosign signature artifact next
// to the image in the registry, exactly as `cosign sign` would.
func signImage(t *testing.T, digest name.Digest, sv signature.SignerVerifier) {
	t.Helper()

	payloadBytes, err := (&payload.Cosign{Image: digest}).MarshalJSON()
	require.NoError(t, err)

	sig, err := sv.SignMessage(bytes.NewReader(payloadBytes))
	require.NoError(t, err)
	b64sig := base64.StdEncoding.EncodeToString(sig)

	ociSig, err := static.NewSignature(payloadBytes, b64sig)
	require.NoError(t, err)

	se, err := ociremote.SignedEntity(digest)
	require.NoError(t, err)
	newSE, err := mutate.AttachSignatureToEntity(se, ociSig)
	require.NoError(t, err)
	require.NoError(t, ociremote.WriteSignatures(digest.Repository, newSE))
}

func TestVerifyImage_Signed(t *testing.T) {
	host := newTestRegistry(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:latest")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	sv, pubPEM := ephemeralKey(t)
	signImage(t, digest, sv)

	res, err := VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{pubPEM},
	})
	require.NoError(t, err)
	assert.Equal(t, ref.Name(), res.Reference)
	assert.Equal(t, digest.DigestStr(), res.DigestString)
	assert.Contains(t, res.Digest, "@sha256:")
	// The returned digest must pin the exact image we pushed.
	assert.Equal(t, digest.Name(), res.Digest)
}

func TestVerifyImage_NewBundleMessageSignature(t *testing.T) {
	host := newTestRegistryWithReferrers(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:new-bundle-signature")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	img, err := remote.Image(digest)
	require.NoError(t, err)
	manifest, err := img.RawManifest()
	require.NoError(t, err)
	publicKey := attachNewBundle(t, digest, &sgsign.PlainData{Data: manifest}, "message-signature")

	res, err := VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{publicKey},
	})
	require.NoError(t, err)
	assert.Equal(t, digest.Name(), res.Digest)
}

func TestVerifyImage_NewBundleDSSECosignSignature(t *testing.T) {
	host := newTestRegistryWithReferrers(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:new-bundle-dsse-signature")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)
	publicKey := attachNewBundle(t, digest, &sgsign.DSSEData{
		Data:        cosignSignTestStatement(t, digest),
		PayloadType: sgbundle.IntotoMediaType,
	}, "dsse-envelope")

	res, err := VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{publicKey},
	})
	require.NoError(t, err)
	assert.Equal(t, digest.Name(), res.Digest)
}

func TestVerifyImage_NewBundleDSSECosignSignatureWrongKey(t *testing.T) {
	host := newTestRegistryWithReferrers(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:new-bundle-dsse-signature-wrong-key")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)
	attachNewBundle(t, digest, &sgsign.DSSEData{
		Data:        cosignSignTestStatement(t, digest),
		PayloadType: sgbundle.IntotoMediaType,
	}, "dsse-envelope")
	_, wrongPublicKey := ephemeralKey(t)

	_, err = VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{wrongPublicKey},
	})
	require.ErrorIs(t, err, ErrInvalidSignature)
}

func TestVerifyImage_OfficialKrknHubMultiarchImage(t *testing.T) {
	if os.Getenv("KRKN_VERIFY_LIVE_REGISTRY") != "1" {
		t.Skip("set KRKN_VERIFY_LIVE_REGISTRY=1 to run the official-image registry integration test")
	}
	// Run with: KRKN_VERIFY_LIVE_REGISTRY=1 CGO_ENABLED=0 go test -tags containers_image_openpgp ./pkg/verify -run TestVerifyImage_OfficialKrknHubMultiarchImage
	// Pin the official node-cpu-hog image so this integration test verifies the
	// same immutable artifact even if the upstream tag is later republished.
	const ref = "containers.krkn-chaos.dev/krkn-chaos/krkn-hub-multiarch@sha256:9df16335084b55576aed1bff2570207e4f780b6c5498c2ca2d3b13500ced0afe"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := VerifyImage(ctx, ref, Options{})
	require.NoError(t, err)
	assert.Equal(t, ref, result.Digest)
}

func TestVerifyImage_DSSEAttestationAloneIsNotImageSignature(t *testing.T) {
	host := newTestRegistryWithReferrers(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:attestation-only")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)
	publicKey := attachNewBundle(t, digest, &sgsign.DSSEData{
		Data:        cyclonedxTestStatement(t, digest),
		PayloadType: sgbundle.IntotoMediaType,
	}, "dsse-envelope")

	_, err = VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{publicKey},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnsigned)
}

func TestVerifyImage_DSSEAttestationDoesNotBlockLegacySignature(t *testing.T) {
	host := newTestRegistryWithReferrers(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:legacy-signature-with-attestation")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	legacySigner, legacyPublicKey := ephemeralKey(t)
	signImage(t, digest, legacySigner)
	attestationPublicKey := attachNewBundle(t, digest, &sgsign.DSSEData{
		Data:        cyclonedxTestStatement(t, digest),
		PayloadType: sgbundle.IntotoMediaType,
	}, "dsse-envelope")

	res, err := VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{legacyPublicKey, attestationPublicKey},
	})
	require.NoError(t, err)
	assert.Equal(t, digest.Name(), res.Digest)
}

func TestVerifyImage_UntrustedDSSESignatureDoesNotBlockTrustedLegacySignature(t *testing.T) {
	host := newTestRegistryWithReferrers(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:trusted-legacy-with-untrusted-dsse-signature")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	legacySigner, legacyPublicKey := ephemeralKey(t)
	signImage(t, digest, legacySigner)
	attachNewBundle(t, digest, &sgsign.DSSEData{
		Data:        cosignSignTestStatement(t, digest),
		PayloadType: sgbundle.IntotoMediaType,
	}, "dsse-envelope")

	result, err := VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{legacyPublicKey},
	})
	require.NoError(t, err)
	assert.Equal(t, digest.Name(), result.Digest)
}

func TestVerifyImage_Unsigned(t *testing.T) {
	host := newTestRegistry(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:unsigned")
	require.NoError(t, err)
	_ = pushRandomImage(t, ref)

	sv, pubPEM := ephemeralKey(t)
	_ = sv // key present but the image was never signed

	_, err = VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{pubPEM},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUnsigned), "expected ErrUnsigned, got %v", err)
}

func TestVerifyImage_WrongKey(t *testing.T) {
	host := newTestRegistry(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:wrongkey")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	// Sign with one key...
	signer, _ := ephemeralKey(t)
	signImage(t, digest, signer)

	// ...but verify while trusting only a different key (plus the embedded one).
	_, otherPubPEM := ephemeralKey(t)
	_, err = VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{otherPubPEM},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidSignature), "expected ErrInvalidSignature, got %v", err)
}

func TestVerifyImage_Tampered(t *testing.T) {
	host := newTestRegistry(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:tampered")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	// Attach a signature whose payload references the image but whose signature
	// bytes are garbage: signatures are present, but none verify.
	payloadBytes, err := (&payload.Cosign{Image: digest}).MarshalJSON()
	require.NoError(t, err)
	ociSig, err := static.NewSignature(payloadBytes, base64.StdEncoding.EncodeToString([]byte("not-a-real-signature")))
	require.NoError(t, err)
	se, err := ociremote.SignedEntity(digest)
	require.NoError(t, err)
	newSE, err := mutate.AttachSignatureToEntity(se, ociSig)
	require.NoError(t, err)
	require.NoError(t, ociremote.WriteSignatures(digest.Repository, newSE))

	_, pubPEM := ephemeralKey(t)
	_, err = VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{pubPEM},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidSignature), "expected ErrInvalidSignature, got %v", err)
}

func TestVerifyImage_RegistryUnreachable(t *testing.T) {
	// Port 1 is not listening; resolving the digest must fail.
	_, err := VerifyImage(context.Background(), "127.0.0.1:1/krkn/scenario:latest", Options{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRegistryUnreachable), "expected ErrRegistryUnreachable, got %v", err)
}

func TestVerifyImage_InvalidReference(t *testing.T) {
	_, err := VerifyImage(context.Background(), "NOT A VALID REF", Options{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrInvalidReference), "expected ErrInvalidReference, got %v", err)
}

func TestVerifyImage_MissingImage(t *testing.T) {
	host := newTestRegistry(t)
	// Nothing was pushed to this repo.
	_, err := VerifyImage(context.Background(), host+"/krkn/absent:latest", Options{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRegistryUnreachable), "expected ErrRegistryUnreachable, got %v", err)
}

func TestNew_EmbeddedKeyLoads(t *testing.T) {
	// The embedded key alone must be enough to build a verifier.
	v, err := New(Options{})
	require.NoError(t, err)
	require.NotNil(t, v)
	assert.Len(t, v.verifiers, 1)
}

func TestNew_AdditionalKeyAppended(t *testing.T) {
	_, pubPEM := ephemeralKey(t)
	v, err := New(Options{AdditionalPublicKeys: [][]byte{pubPEM}})
	require.NoError(t, err)
	assert.Len(t, v.verifiers, 2, "embedded key + one additional key")
}

func TestNew_InvalidAdditionalKey(t *testing.T) {
	_, err := New(Options{AdditionalPublicKeys: [][]byte{[]byte("-----BEGIN PUBLIC KEY-----\ngarbage\n-----END PUBLIC KEY-----")}})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNoTrustedKeys), "expected ErrNoTrustedKeys, got %v", err)
}

func TestVerifyImage_MultiKeyRotation(t *testing.T) {
	// Simulate rotation: image signed with the "new" key, verifier trusts both
	// the embedded (old) key and the new key.
	host := newTestRegistry(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:rotate")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	newSigner, newPubPEM := ephemeralKey(t)
	signImage(t, digest, newSigner)

	res, err := VerifyImage(context.Background(), ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{newPubPEM},
	})
	require.NoError(t, err)
	assert.Equal(t, digest.Name(), res.Digest)
}

// TestVerifyImage_ContextCancellationWins proves the run's context is always
// honoured even when a caller supplies its own remote.WithContext. A cancelled
// context must abort verification: if a caller-provided WithContext could
// override ours, the image (which is present and correctly signed) would verify
// successfully. The mandatory context is appended last so it wins.
func TestVerifyImage_ContextCancellationWins(t *testing.T) {
	host := newTestRegistry(t)
	ref, err := name.ParseReference(host + "/krkn/scenario:ctx")
	require.NoError(t, err)
	digest := pushRandomImage(t, ref)

	sv, pubPEM := ephemeralKey(t)
	signImage(t, digest, sv)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before the call so every request must fail

	_, err = VerifyImage(ctx, ref.Name(), Options{
		AdditionalPublicKeys: [][]byte{pubPEM},
		// A malicious/careless caller trying to substitute a live context.
		RemoteOptions: []remote.Option{remote.WithContext(context.Background())},
	})
	require.Error(t, err, "cancelled context must abort verification, not succeed")
	assert.True(t, errors.Is(err, ErrRegistryUnreachable), "expected ErrRegistryUnreachable, got %v", err)
}

// TestIsRegistryError covers the classification that keeps transport/network
// failures (operational) distinct from cryptographic trust failures. A 404 is
// deliberately NOT a registry error: a missing signature tag means unsigned.
func TestIsRegistryError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("boom"), false},
		{"context canceled", context.Canceled, true},
		{"context deadline", context.DeadlineExceeded, true},
		{"http 401 unauthorized", &transport.Error{StatusCode: http.StatusUnauthorized}, true},
		{"http 500 server error", &transport.Error{StatusCode: http.StatusInternalServerError}, true},
		{"http 404 not found", &transport.Error{StatusCode: http.StatusNotFound}, false},
		{"net dns error", &net.DNSError{Err: "no such host"}, true},
		{"url error", &url.Error{Op: "Get", Err: errors.New("connection refused")}, true},
		{"wrapped 500", &url.Error{Op: "Get", Err: &transport.Error{StatusCode: http.StatusBadGateway}}, true},
		{"wrapped 404", &url.Error{Op: "Get", Err: &transport.Error{StatusCode: http.StatusNotFound}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isRegistryError(tc.err))
		})
	}
}

// Guard: the embedded public key must be a valid PEM public key at all times.
func TestEmbeddedPublicKey_Valid(t *testing.T) {
	assert.True(t, strings.Contains(string(embeddedPublicKey), "BEGIN PUBLIC KEY"))
	_, err := cryptoutils.UnmarshalPEMToPublicKey(embeddedPublicKey)
	require.NoError(t, err)
}
