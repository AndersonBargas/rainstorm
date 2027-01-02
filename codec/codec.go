// Package codec contains sub-packages with different codecs that can be used
// to encode and decode entities in Rainstorm.
package codec

// MarshalUnmarshaler represents a codec used to marshal and unmarshal entities.
type MarshalUnmarshaler interface {
	// Marshal encodes v.
	Marshal(v interface{}) ([]byte, error)
	// Unmarshal decodes b into v.
	Unmarshal(b []byte, v interface{}) error
	// Name returns the stable codec identifier stored in Rainstorm metadata.
	Name() string
}

// Sealer is a codec that can also encrypt small values. EncryptIndexes uses it.
type Sealer interface {
	MarshalUnmarshaler
	// Seal encrypts and authenticates plain. Sealing it again gives another result.
	Seal(plain, context []byte) ([]byte, error)
	// Open gives back what was sealed with the same context, and an error for
	// anything else.
	Open(sealed, context []byte) ([]byte, error)
}

// KeyMarshaler is a codec that encodes a value in another way when it is a key or an
// indexed value. Those are found by comparing bytes, so the same value must always
// give the same ones. A codec whose Marshal does not do that, as one that encrypts,
// needs it.
type KeyMarshaler interface {
	MarshalUnmarshaler
	// MarshalKey encodes v. Equal values give equal bytes.
	MarshalKey(v interface{}) ([]byte, error)
}
