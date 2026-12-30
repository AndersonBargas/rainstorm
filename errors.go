package rainstorm

import (
	"errors"
	"fmt"

	"github.com/AndersonBargas/rainstorm/v6/index"
)

// Errors
var (
	// ErrNoID is returned when no ID field or id tag is found in the struct.
	ErrNoID = errors.New("missing struct tag id or ID field")

	// ErrZeroID is returned when the ID field is a zero value.
	ErrZeroID = errors.New("id field must not be a zero value")

	// ErrBadType is returned when a method receives an unexpected value type.
	ErrBadType = errors.New("provided data must be a struct or a pointer to struct")

	// ErrAlreadyExists is returned when trying to set an existing value on a field that has a unique index.
	ErrAlreadyExists = index.ErrAlreadyExists

	// ErrNilParam is returned when the specified param is expected to be not nil.
	ErrNilParam = index.ErrNilParam

	// ErrNilContext is returned when a nil context.Context is passed to an operation that requires a context.
	ErrNilContext = index.ErrNilContext

	// ErrUnknownTag is returned when an unexpected tag is specified.
	ErrUnknownTag = errors.New("unknown tag")

	// ErrIdxNotFound is returned when the specified index is not found.
	ErrIdxNotFound = errors.New("index not found")

	// ErrSlicePtrNeeded is returned when an unexpected value is given, instead of a pointer to slice.
	ErrSlicePtrNeeded = errors.New("provided target must be a pointer to slice")

	// ErrStructPtrNeeded is returned when an unexpected value is given, instead of a pointer to struct.
	ErrStructPtrNeeded = errors.New("provided target must be a pointer to struct")

	// ErrPtrNeeded is returned when an unexpected value is given, instead of a pointer.
	ErrPtrNeeded = errors.New("provided target must be a pointer to a valid variable")

	// ErrNoName is returned when the specified struct has no name.
	ErrNoName = errors.New("provided target must have a name")

	// ErrNotFound is returned when the specified record is not saved in the bucket.
	ErrNotFound = index.ErrNotFound

	// ErrIncompatibleValue is returned when trying to set a value with a different type than the chosen field
	ErrIncompatibleValue = errors.New("incompatible value")

	// ErrDifferentCodec is returned when using a codec different than the first codec used with the bucket.
	ErrDifferentCodec = errors.New("the selected codec is incompatible with this bucket")

	// ErrSealerNeeded is returned when EncryptIndexes is used with a codec that does
	// not encrypt.
	ErrSealerNeeded = errors.New("encrypted indexes need a codec that is a codec.Sealer")

	// ErrReIndexNeeded is returned with EncryptIndexes when a type has records from
	// before the option, or from before one of its indexes. Call ReIndex with it.
	ErrReIndexNeeded = errors.New("the records have no encrypted index yet: reindex this type")

	// ErrTxFromDifferentDB is returned when Attach receives a bbolt transaction
	// that belongs to a different database.
	ErrTxFromDifferentDB = errors.New("transaction belongs to a different database")
)

// wrapError adds operation context to an error while preserving classification.
// It returns nil when err is nil.
func wrapError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("rainstorm %s: %w", operation, err)
}
