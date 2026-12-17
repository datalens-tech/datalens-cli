package cloudauth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"time"
)

func encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func randomValue() string {
	var b [32]byte
	rand.Read(b[:])
	return encode(b[:])
}

// Keyring entries must be text on all platforms.
func generateDPoPKey() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, failure("Cannot create the Cloud session key.")
	}
	return base64.StdEncoding.AppendEncode(nil, x509.MarshalPKCS1PrivateKey(key)), nil
}

func parseDPoPKey(data []byte) (*rsa.PrivateKey, error) {
	der, err := base64.StdEncoding.AppendDecode(nil, data)
	if err != nil {
		return nil, err
	}
	return x509.ParsePKCS1PrivateKey(der)
}

func publicJWK(key *rsa.PublicKey) map[string]string {
	return map[string]string{
		"e":   encode(big.NewInt(int64(key.E)).Bytes()),
		"kty": "RSA",
		"n":   encode(key.N.Bytes()),
	}
}

func thumbprint(key *rsa.PublicKey) string {
	// IAM uses SHA-512 over the canonical JWK. json.Marshal sorts the keys.
	jwk, _ := json.Marshal(publicJWK(key))
	sum := sha512.Sum512(jwk)
	return encode(sum[:])
}

func proof(key *rsa.PrivateKey, target string, now time.Time) (string, error) {
	header, _ := json.Marshal(map[string]any{
		"typ": "dpop+jwt",
		"alg": "RS256",
		"jwk": publicJWK(&key.PublicKey),
	})
	claims, _ := json.Marshal(map[string]any{
		"htm": http.MethodPost,
		"htu": target,
		"iat": now.Unix(),
		"jti": randomValue(),
	})

	input := encode(header) + "." + encode(claims)
	sum := sha256.Sum256([]byte(input))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return input + "." + encode(signature), nil
}
