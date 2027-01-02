// Package aes provides an AES-GCM encrypted codec that wraps another
// codec.MarshalUnmarshaler. The inner codec performs serialization and
// the AES layer encrypts the resulting bytes.
package aes

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"io"

	"github.com/AndersonBargas/rainstorm/v6/codec"
)

const name = "aes-"

var (
	_ codec.Sealer       = (*AES)(nil)
	_ codec.KeyMarshaler = (*AES)(nil)
)

// AES is an Codec that encrypts the data and uses a sub marshaller to actually serialize the data
type AES struct {
	subMarshaller codec.MarshalUnmarshaler
	aesGCM        cipher.AEAD
}

// NewAES creates a new AES encryption marshaller. It takes a sub marshaller to actually serialize the data and a 16/32 bytes private key to
// encrypt all data using AES in GCM block mode.
func NewAES(subMarshaller codec.MarshalUnmarshaler, key []byte) (*AES, error) {
	aesCipher, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("error creating AES cipher: %w", err)
	}

	aesGCM, err := cipher.NewGCM(aesCipher)
	if err != nil {
		return nil, fmt.Errorf("error creating GCM block mode: %w", err)
	}

	return &AES{
		subMarshaller: subMarshaller,
		aesGCM:        aesGCM,
	}, nil
}

// Name returns a compound of the inner marshaller prefixed by 'aes-'
func (c *AES) Name() string {
	// Return a dynamic name, because the marshalling will also fail if the inner marshalling changes.
	return name + c.subMarshaller.Name()
}

// Marshal marshals the given data object to an encrypted byte array
func (c *AES) Marshal(v interface{}) ([]byte, error) {
	data, err := c.subMarshaller.Marshal(v)
	if err != nil {
		return nil, err
	}

	return c.Seal(data, nil)
}

// MarshalKey encodes a key or an indexed value with the inner codec, without encrypting
// it: encrypted twice, the same value gives different bytes and is never found.
func (c *AES) MarshalKey(v interface{}) ([]byte, error) {
	if inner, ok := c.subMarshaller.(codec.KeyMarshaler); ok {
		return inner.MarshalKey(v)
	}
	return c.subMarshaller.Marshal(v)
}

// Unmarshal unmarshals the given encrypted byte array to the given type
func (c *AES) Unmarshal(data []byte, v interface{}) error {
	decrypted, err := c.Open(data, nil)
	if err != nil {
		return err
	}

	return c.subMarshaller.Unmarshal(decrypted, v)
}

// Seal encrypts plain, and binds it to context, which is not in the result.
func (c *AES) Seal(plain, context []byte) ([]byte, error) {
	nonce := make([]byte, c.aesGCM.NonceSize(), c.aesGCM.NonceSize()+len(plain)+c.aesGCM.Overhead())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("error reading random nonce: %w", err)
	}
	return c.aesGCM.Seal(nonce, nonce, plain, context), nil
}

// Open decrypts what Seal made with the same context.
func (c *AES) Open(sealed, context []byte) ([]byte, error) {
	nonceSize := c.aesGCM.NonceSize()
	if len(sealed) < nonceSize {
		return nil, fmt.Errorf("not enough data for aes decryption (%d < %d)", len(sealed), nonceSize)
	}

	plain, err := c.aesGCM.Open(nil, sealed[:nonceSize], sealed[nonceSize:], context)
	if err != nil {
		return nil, fmt.Errorf("error decrypting data: %w", err)
	}
	return plain, nil
}
