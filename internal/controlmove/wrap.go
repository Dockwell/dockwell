// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

// The bundle's key reaches the new machine sealed twice: under a key from the
// ticket's secret, so only who holds the ticket opens it, and then to the key
// the new machine made for the move alone, with HPKE, so only the machine that
// asked does. Either alone keeps it shut.
var (
	kem  = hpke.DHKEM(ecdh.X25519())
	kdf  = hpke.HKDFSHA256()
	aead = hpke.AES256GCM()
)

func wrapInfo(moveID, install string) []byte {
	return []byte("dockwell.control-move.v1\x00" + moveID + "\x00" + install)
}

func secretKey(secret []byte, moveID, install string) ([]byte, error) {
	return hkdf.Key(sha256.New, secret, []byte(moveID), "dockwell control move key\x00"+install, 32)
}

// ReceiverKey is the key a new machine makes for one move.
type ReceiverKey struct {
	private hpke.PrivateKey
	public  []byte
}

// NewReceiverKey makes a receiver key.
func NewReceiverKey() (*ReceiverKey, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	pk, err := hpke.NewDHKEMPrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return &ReceiverKey{private: pk, public: priv.PublicKey().Bytes()}, nil
}

// Public is what the new machine sends.
func (k *ReceiverKey) Public() []byte { return append([]byte(nil), k.public...) }

// WrapKey seals a bundle's key for the machine that sent receiver, and holds
// the move's secret.
func WrapKey(bundleKey, receiver, secret []byte, moveID, install string) ([]byte, error) {
	inner, err := secretKey(secret, moveID, install)
	if err != nil {
		return nil, err
	}
	defer clear(inner)
	block, err := aes.NewCipher(inner)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	sealed := gcm.Seal(nonce, nonce, bundleKey, wrapInfo(moveID, install))
	pub, err := kem.NewPublicKey(receiver)
	if err != nil {
		return nil, fmt.Errorf("the new machine's key isn't an X25519 key: %w", err)
	}
	return hpke.Seal(pub, kdf, aead, wrapInfo(moveID, install), sealed)
}

// UnwrapKey opens what WrapKey sealed.
func (k *ReceiverKey) UnwrapKey(wrapped, secret []byte, moveID, install string) ([]byte, error) {
	sealed, err := hpke.Open(k.private, kdf, aead, wrapInfo(moveID, install), wrapped)
	if err != nil {
		return nil, errors.New("can't open the bundle's key: it wasn't sealed for this machine and this move")
	}
	inner, err := secretKey(secret, moveID, install)
	if err != nil {
		return nil, err
	}
	defer clear(inner)
	block, err := aes.NewCipher(inner)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(sealed) < gcm.NonceSize() {
		return nil, errors.New("can't open the bundle's key: it's cut short")
	}
	key, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], wrapInfo(moveID, install))
	if err != nil {
		return nil, errors.New("can't open the bundle's key: it wasn't sealed with this ticket")
	}
	return key, nil
}
