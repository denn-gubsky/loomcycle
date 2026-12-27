package kms

import (
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/mlkem"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/awsauth"
)

// awsClient talks to AWS KMS's JSON 1.1 API, signing each request with SigV4.
// AWS keys have no versions loomcycle can name (rotation keeps the old
// material behind the same key id), so every returned version is 0.
type awsClient struct {
	base
	endpoint, region, keyID         string
	akidCred, secretCred, tokenCred string

	mu  sync.Mutex
	pub crypto.PublicKey // cached GetPublicKey result
	arn string           // the key it belongs to: an alias may be moved to another
}

func newAWS(b base, r Ref, endpoint string) *awsClient {
	if endpoint == "" {
		endpoint = "https://kms." + r.Region + ".amazonaws.com"
	}
	return &awsClient{base: b, endpoint: strings.TrimRight(endpoint, "/"), region: r.Region, keyID: r.KeyID,
		akidCred: r.AccessKeyIDCred, secretCred: r.SecretAccessKeyCred, tokenCred: r.SessionTokenCred}
}

// awsContextKey carries the associated data in an encryption context, which
// AWS binds into the ciphertext exactly as an AEAD binds its associated data.
const awsContextKey = "loomcycle-aad"

// call POSTs one KMS action and decodes the response into out. decryptish
// marks decrypt and verify calls, where an invalid-input answer means "does
// not open" rather than a malformed request.
func (c *awsClient) call(ctx context.Context, op, action string, in, out any, decryptish bool) error {
	akid, err := c.secret(ctx, c.akidCred)
	if err != nil {
		return err
	}
	secret, err := c.secret(ctx, c.secretCred)
	if err != nil {
		return err
	}
	var token string
	if c.tokenCred != "" {
		if token, err = c.secret(ctx, c.tokenCred); err != nil {
			return err
		}
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	defer clear(body)
	req, err := newJSONRequest(http.MethodPost, c.endpoint+"/", body, "application/x-amz-json-1.1")
	if err != nil {
		return err
	}
	req.Header.Set("X-Amz-Target", "TrentService."+action)
	awsauth.SignRequest(req, body, awsauth.Credentials{AccessKeyID: akid, SecretAccessKey: secret, SessionToken: token}, c.region, "kms", c.now())
	status, resp, err := c.send(ctx, op, req)
	if err != nil {
		return err
	}
	defer clear(resp)
	if status < 200 || status > 299 {
		return errf(c.kind, op, awsErrorSentinel(status, resp, decryptish), status, awsErrorType(resp))
	}
	if out != nil && json.Unmarshal(resp, out) != nil {
		return errf(c.kind, op, ErrUnavailable, status, "malformed response")
	}
	return nil
}

// awsErrorType is the error's type name (e.g. "InvalidCiphertextException"),
// which is fixed text and safe to report; the message is not used.
func awsErrorType(resp []byte) string {
	var e struct {
		Type string `json:"__type"`
	}
	_ = json.Unmarshal(resp, &e)
	if i := strings.LastIndexByte(e.Type, '#'); i >= 0 {
		e.Type = e.Type[i+1:]
	}
	if len(e.Type) > 64 || strings.ContainsAny(e.Type, " \n") {
		return ""
	}
	return e.Type
}

func awsErrorSentinel(status int, resp []byte, decryptish bool) error {
	switch awsErrorType(resp) {
	case "AccessDeniedException", "UnrecognizedClientException", "InvalidSignatureException",
		"ExpiredTokenException", "IncompleteSignature", "MissingAuthenticationToken", "InvalidClientTokenId":
		return ErrDenied
	case "NotFoundException":
		return ErrNotFound
	case "InvalidCiphertextException", "IncorrectKeyException", "KMSInvalidSignatureException", "KMSInvalidMacException":
		return ErrDecrypt
	case "ThrottlingException", "KMSInternalException", "DependencyTimeoutException", "LimitExceededException":
		return ErrUnavailable
	case "DisabledException", "KMSInvalidStateException", "InvalidKeyUsageException", "UnsupportedOperationException":
		return ErrRejected
	}
	return classifyStatus(status, decryptish)
}

func (c *awsClient) encAlg() string {
	if isRSAOAEP(c.keyType) {
		return "RSAES_OAEP_SHA_256"
	}
	return "SYMMETRIC_DEFAULT"
}

func (c *awsClient) encContext(aad []byte) map[string]string {
	if len(aad) == 0 {
		return nil
	}
	return map[string]string{awsContextKey: b64(aad)}
}

func (c *awsClient) Encrypt(ctx context.Context, plaintext, aad []byte) ([]byte, int, error) {
	const op = "encrypt"
	if err := c.need(op, isEncrypting(c.keyType)); err != nil {
		return nil, 0, err
	}
	if isRSAOAEP(c.keyType) {
		if err := c.noAAD(op, aad); err != nil {
			return nil, 0, err
		}
	}
	in := map[string]any{"KeyId": c.keyID, "Plaintext": b64(plaintext), "EncryptionAlgorithm": c.encAlg()}
	if ec := c.encContext(aad); ec != nil {
		in["EncryptionContext"] = ec
	}
	var out struct {
		CiphertextBlob string
	}
	if err := c.call(ctx, op, "Encrypt", in, &out, false); err != nil {
		return nil, 0, err
	}
	body, err := base64.StdEncoding.DecodeString(out.CiphertextBlob)
	if err != nil || len(body) == 0 {
		return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "malformed ciphertext in response")
	}
	return body, 0, nil
}

func (c *awsClient) Decrypt(ctx context.Context, body, aad []byte) ([]byte, int, error) {
	const op = "decrypt"
	if err := c.need(op, isEncrypting(c.keyType)); err != nil {
		return nil, 0, err
	}
	if isRSAOAEP(c.keyType) {
		if err := c.noAAD(op, aad); err != nil {
			return nil, 0, err
		}
	}
	// KeyId is always sent, so a ciphertext of another key in the account is
	// refused rather than opened with that key.
	in := map[string]any{"KeyId": c.keyID, "CiphertextBlob": b64(body), "EncryptionAlgorithm": c.encAlg()}
	if ec := c.encContext(aad); ec != nil {
		in["EncryptionContext"] = ec
	}
	var out struct {
		Plaintext string
	}
	if err := c.call(ctx, op, "Decrypt", in, &out, true); err != nil {
		return nil, 0, err
	}
	pt, err := base64.StdEncoding.DecodeString(out.Plaintext)
	if err != nil {
		return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "malformed plaintext in response")
	}
	return pt, 0, nil
}

// Rewrap uses ReEncrypt, which keeps the plaintext inside KMS, under the same
// key and context: after a rotation the result is under the newest material.
func (c *awsClient) Rewrap(ctx context.Context, body, aad []byte) ([]byte, int, error) {
	const op = "rewrap"
	if err := c.need(op, isEncrypting(c.keyType)); err != nil {
		return nil, 0, err
	}
	if isRSAOAEP(c.keyType) {
		if err := c.noAAD(op, aad); err != nil {
			return nil, 0, err
		}
	}
	in := map[string]any{
		"CiphertextBlob": b64(body), "SourceKeyId": c.keyID, "DestinationKeyId": c.keyID,
		"SourceEncryptionAlgorithm": c.encAlg(), "DestinationEncryptionAlgorithm": c.encAlg(),
	}
	if ec := c.encContext(aad); ec != nil {
		in["SourceEncryptionContext"], in["DestinationEncryptionContext"] = ec, ec
	}
	var out struct {
		CiphertextBlob string
	}
	if err := c.call(ctx, op, "ReEncrypt", in, &out, true); err != nil {
		return nil, 0, err
	}
	nb, err := base64.StdEncoding.DecodeString(out.CiphertextBlob)
	if err != nil || len(nb) == 0 {
		return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "malformed ciphertext in response")
	}
	return nb, 0, nil
}

// DecryptOAEP: an AWS asymmetric key has one version, so version is ignored.
func (c *awsClient) DecryptOAEP(ctx context.Context, ct []byte, _ int) ([]byte, int, error) {
	if err := c.need("decrypt", isRSAOAEP(c.keyType)); err != nil {
		return nil, 0, err
	}
	return c.Decrypt(ctx, ct, nil)
}

func (c *awsClient) macAlg() string {
	if c.keyType == HMACSHA512 {
		return "HMAC_SHA_512"
	}
	return "HMAC_SHA_256"
}

func (c *awsClient) MAC(ctx context.Context, data []byte) ([]byte, int, error) {
	const op = "mac"
	if err := c.need(op, isMAC(c.keyType)); err != nil {
		return nil, 0, err
	}
	var out struct {
		Mac string
	}
	if err := c.call(ctx, op, "GenerateMac", map[string]any{"KeyId": c.keyID, "Message": b64(data), "MacAlgorithm": c.macAlg()}, &out, false); err != nil {
		return nil, 0, err
	}
	mac, err := base64.StdEncoding.DecodeString(out.Mac)
	if err != nil || len(mac) == 0 {
		return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "malformed mac in response")
	}
	return mac, 0, nil
}

func (c *awsClient) VerifyMAC(ctx context.Context, data, mac []byte, _ int) (bool, int, error) {
	const op = "verify_mac"
	if err := c.need(op, isMAC(c.keyType)); err != nil {
		return false, 0, err
	}
	var out struct {
		MacValid bool
	}
	err := c.call(ctx, op, "VerifyMac", map[string]any{"KeyId": c.keyID, "Message": b64(data), "Mac": b64(mac), "MacAlgorithm": c.macAlg()}, &out, true)
	switch {
	case err == nil:
		return out.MacValid, 0, nil
	case errors.Is(err, ErrDecrypt): // KMSInvalidMacException: not a match
		return false, 0, nil
	}
	return false, 0, err
}

func (c *awsClient) sigAlg() string {
	switch {
	case c.keyType == ECDSAP256:
		return "ECDSA_SHA_256"
	case isMLDSA(c.keyType):
		return "ML_DSA_SHAKE_256"
	}
	return "RSASSA_PSS_SHA_256"
}

// Sign sends the SHA-256 digest (MessageType DIGEST) for ECDSA and RSA: it
// signs data of any size in one call, and is what ECDSA_SHA_256 and
// RSASSA_PSS_SHA_256 sign anyway. For ML-DSA see signMessage. An ECDSA
// signature comes back as DER and is returned as r||s.
func (c *awsClient) Sign(ctx context.Context, data []byte) ([]byte, int, error) {
	const op = "sign"
	if err := c.need(op, isSigning(c.keyType)); err != nil {
		return nil, 0, err
	}
	message, messageType, muARN, err := c.signMessage(ctx, data)
	if err != nil {
		return nil, 0, err
	}
	var out struct {
		KeyId     string
		Signature string
	}
	if err := c.call(ctx, op, "Sign", map[string]any{"KeyId": c.keyID, "Message": b64(message), "MessageType": messageType, "SigningAlgorithm": c.sigAlg()}, &out, false); err != nil {
		return nil, 0, err
	}
	// An alias moved after its public key was cached: forget the key, or
	// verify and public_key would go on with the old one.
	c.mu.Lock()
	if c.arn != out.KeyId {
		c.pub, c.arn = nil, ""
	}
	c.mu.Unlock()
	if muARN != "" && out.KeyId != muARN {
		// The mu was made with the old key, so this is a signature of nothing.
		// A retry reads the new key.
		return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "the alias now names another key")
	}
	sig, err := base64.StdEncoding.DecodeString(out.Signature)
	if err != nil || len(sig) == 0 {
		return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "malformed signature in response")
	}
	if c.keyType == ECDSAP256 {
		if sig, err = derToRaw(sig); err != nil {
			return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "malformed signature in response")
		}
	}
	if err := c.checkMLDSASignature(sig); err != nil {
		return nil, 0, err
	}
	return sig, 0, nil
}

// awsRawLimit is the longest message AWS signs as is.
const awsRawLimit = 4096

// signMessage is what Sign sends for data. ML-DSA signs the data itself, so it
// goes as is while AWS takes it (1 to 4096 bytes) and otherwise as the
// external mu, which needs the public key: muARN is then the key it was read
// from.
func (c *awsClient) signMessage(ctx context.Context, data []byte) (message []byte, messageType, muARN string, err error) {
	if !isMLDSA(c.keyType) {
		d := sha256.Sum256(data)
		return d[:], "DIGEST", "", nil
	}
	if len(data) > 0 && len(data) <= awsRawLimit {
		return data, "RAW", "", nil
	}
	pub, arn, err := c.publicKey(ctx)
	if err != nil {
		return nil, "", "", err
	}
	if arn == "" {
		return nil, "", "", errf(c.kind, "sign", ErrUnavailable, 0, "the public key came without its key id")
	}
	return externalMu(pub.(*mldsa.PublicKey), data), "EXTERNAL_MU", arn, nil
}

// Verify checks locally against the key's public half (one cached
// GetPublicKey), so a verify costs no KMS call after the first.
func (c *awsClient) Verify(ctx context.Context, data, sig []byte, _ int) (bool, int, error) {
	const op = "verify"
	if err := c.need(op, isSigning(c.keyType)); err != nil {
		return false, 0, err
	}
	pub, _, err := c.PublicKey(ctx, 0)
	if err != nil {
		return false, 0, err
	}
	return verifyLocal(c.keyType, pub, data, sig), 0, nil
}

func (c *awsClient) PublicKey(ctx context.Context, _ int) (crypto.PublicKey, int, error) {
	if err := c.need("public_key", hasPublicKey(c.keyType)); err != nil {
		return nil, 0, err
	}
	pub, _, err := c.publicKey(ctx)
	return pub, 0, err
}

// publicKey returns the public key and the ARN of the key it is of. It is cached,
// except for a KEM key: AWS gives the new one when an alias has moved, and none
// for a key that is to be deleted, while under a cached one data would go on
// being sealed that nothing can open. AWS does give that of a disabled key,
// which opens its data again once enabled.
func (c *awsClient) publicKey(ctx context.Context) (crypto.PublicKey, string, error) {
	const op = "public_key"
	c.mu.Lock()
	cached, arn := c.pub, c.arn
	c.mu.Unlock()
	if cached != nil && !isKEM(c.keyType) {
		return cached, arn, nil
	}
	var out struct {
		KeyId     string
		PublicKey string
	}
	if err := c.call(ctx, op, "GetPublicKey", map[string]any{"KeyId": c.keyID}, &out, false); err != nil {
		return nil, "", err
	}
	der, err := base64.StdEncoding.DecodeString(out.PublicKey)
	if err != nil {
		return nil, "", errf(c.kind, op, ErrUnavailable, 0, "malformed public key in response")
	}
	var pub crypto.PublicKey
	if isKEM(c.keyType) {
		pub, err = mlkemPublic(c.keyType, der)
	} else {
		pub, err = x509.ParsePKIXPublicKey(der)
	}
	if err != nil || !checkPublic(c.keyType, pub) {
		return nil, "", errf(c.kind, op, ErrMismatch, 0, "public key is not a "+c.keyType+" key")
	}
	c.mu.Lock()
	c.pub, c.arn = pub, out.KeyId
	c.mu.Unlock()
	return pub, out.KeyId, nil
}

// DecapsulationVersions: an AWS key has the one version, 0.
func (c *awsClient) DecapsulationVersions(context.Context) ([]int, error) {
	if err := c.need("decrypt", isKEM(c.keyType)); err != nil {
		return nil, err
	}
	return []int{0}, nil
}

// Decapsulate asks AWS for the shared secret of an ML-KEM ciphertext. AWS
// refuses one only for its length, which is checked here; any other gives a
// secret, and a wrong one opens nothing (implicit rejection).
func (c *awsClient) Decapsulate(ctx context.Context, enc []byte, version int) ([]byte, int, error) {
	const op = "decrypt"
	if err := c.need(op, isKEM(c.keyType)); err != nil {
		return nil, 0, err
	}
	if len(enc) != mlkemEncSize(c.keyType) || version != 0 {
		return nil, 0, errf(c.kind, op, ErrDecrypt, 0, "")
	}
	var out struct {
		SharedSecret string
	}
	in := map[string]any{"KeyId": c.keyID, "SharedSecretCiphertextBlob": b64(enc), "EncapsulationAlgorithm": "ML_KEM"}
	if err := c.call(ctx, op, "Decapsulate", in, &out, false); err != nil {
		return nil, 0, err
	}
	secret, err := base64.StdEncoding.DecodeString(out.SharedSecret)
	if err != nil || len(secret) != mlkem.SharedKeySize {
		return nil, 0, errf(c.kind, op, ErrUnavailable, 0, "malformed shared secret in response")
	}
	return secret, 0, nil
}

func (c *awsClient) Describe(ctx context.Context) (KeyInfo, error) {
	var out struct {
		KeyMetadata struct {
			KeySpec  string
			KeyUsage string
			KeyState string
			Enabled  bool
		}
	}
	if err := c.call(ctx, "describe", "DescribeKey", map[string]any{"KeyId": c.keyID}, &out, false); err != nil {
		return KeyInfo{}, err
	}
	m := out.KeyMetadata
	info := KeyInfo{KeyType: awsKeyType(m.KeySpec, m.KeyUsage), Native: m.KeySpec + "/" + m.KeyUsage, Enabled: m.Enabled && m.KeyState == "Enabled"}
	return c.describeResult(info)
}

// awsKeyType maps a KeySpec and KeyUsage onto loomcycle's type.
func awsKeyType(spec, usage string) string {
	switch {
	case spec == "SYMMETRIC_DEFAULT" && usage == "ENCRYPT_DECRYPT":
		return AES256GCM
	case spec == "HMAC_256" && usage == "GENERATE_VERIFY_MAC":
		return HMACSHA256
	case spec == "HMAC_512" && usage == "GENERATE_VERIFY_MAC":
		return HMACSHA512
	case spec == "ECC_NIST_P256" && usage == "SIGN_VERIFY":
		return ECDSAP256
	case spec == "ML_DSA_44" && usage == "SIGN_VERIFY":
		return MLDSA44
	case spec == "ML_DSA_65" && usage == "SIGN_VERIFY":
		return MLDSA65
	case spec == "ML_DSA_87" && usage == "SIGN_VERIFY":
		return MLDSA87
	case spec == "ML_KEM_768" && usage == "ENCAPSULATE_DECAPSULATE":
		return MLKEM768
	case spec == "ML_KEM_1024" && usage == "ENCAPSULATE_DECAPSULATE":
		return MLKEM1024
	}
	bits := map[string]string{"RSA_2048": "2048", "RSA_3072": "3072", "RSA_4096": "4096"}[spec]
	switch {
	case bits != "" && usage == "SIGN_VERIFY":
		return "rsa-pss-" + bits
	case bits != "" && usage == "ENCRYPT_DECRYPT":
		return "rsa-oaep-" + bits
	}
	return ""
}
