package reviewpolicy

import (
	"errors"
	"fmt"
	"io"

	strictjson "sigs.k8s.io/json"
)

const MaxJSONBytes = 4 << 20

// DecodeJSON rejects duplicate, unknown and incorrectly cased fields, trailing
// documents and oversized input. It does not authenticate the input's origin.
func DecodeJSON(r io.Reader, dest any) error {
	data, err := io.ReadAll(io.LimitReader(r, MaxJSONBytes+1))
	if err != nil {
		return err
	}
	if len(data) > MaxJSONBytes {
		return fmt.Errorf("JSON input exceeds 4 MiB")
	}
	strictErrors, err := strictjson.UnmarshalStrict(data, dest)
	if err != nil {
		return err
	}
	return errors.Join(strictErrors...)
}
