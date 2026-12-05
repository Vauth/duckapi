package duck

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
)

// jwk is an RSA public key in JWK form, field order matching the web client.
type jwk struct {
	Alg    string   `json:"alg"`
	E      string   `json:"e"`
	Ext    bool     `json:"ext"`
	KeyOps []string `json:"key_ops"`
	Kty    string   `json:"kty"`
	N      string   `json:"n"`
	Use    string   `json:"use"`
}

// fallbackKey is used only when a fresh key cannot be generated.
var fallbackKey = jwk{
	Alg:    "RSA-OAEP-256",
	E:      "AQAB",
	Ext:    true,
	KeyOps: []string{"encrypt"},
	Kty:    "RSA",
	N:      "tjrgJOnNBEYMGWk-Kn_geFd1EPfqz3yu3ytjEEeD9ee4U7iRZGDVFYW__kijKnoPF9rLSP3k5VhQ9L4GdRaXFR6C0ihsccsMoUzNLIjSwbAKb3WvlCBTpIWhAl6K5lWN3ZqUozqh0QFb1e2GDNTjcnudVnIFUBQdJkYteHRbJM4RLSxa-EOA6GUiH0keoQfSFJnV0SJEOuR8_eXlVzwSh6OrMakUpxCQT27T9ApLU3p8W112kh5EsGXajNuT5M5ka8lDfoiOrCeS8N8shsWhpsHSBqDz1XAcpYXitxcVVEvTiWfmczkY4HVqUg6iEIblu9EC9iP0_ZEkImvjr-Vg-w",
	Use:    "enc",
}

// freshPublicKey generates a per-instance RSA-2048 key pair and returns its
// public JWK, the shape the durableStream body field requires.
func freshPublicKey() jwk {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return fallbackKey
	}
	pub := &key.PublicKey
	return jwk{
		Alg:    "RSA-OAEP-256",
		E:      base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		Ext:    true,
		KeyOps: []string{"encrypt"},
		Kty:    "RSA",
		N:      base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		Use:    "enc",
	}
}

// uuid4 returns a random RFC 4122 version 4 UUID string.
func uuid4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[0:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" +
		hex.EncodeToString(b[6:8]) + "-" + hex.EncodeToString(b[8:10]) + "-" +
		hex.EncodeToString(b[10:16])
}

// uuidHex returns 32 random hex characters, the journey id form.
func uuidHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:])
}

func base64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

func jsonCompact(v any) ([]byte, error) {
	return json.Marshal(v)
}
