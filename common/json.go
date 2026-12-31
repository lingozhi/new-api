package common

import (
	"bytes"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/MoeForge/moego/json"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/gin-gonic/gin/binding"
)

type RawMessage = json.RawMessage

// hostJSONCodec is the single place where the host chooses its JSON engine.
// Swap the implementation here (for example to sonic.ConfigStd) and every
// common.* and kitutil.* JSON helper, including relaykit DTO (un)marshalling,
// follows. Injected from init() rather than main() so tests run on the same
// engine as production: common is imported by virtually every root package
// and test binary, while main() never executes under `go test`.
type hostJSONCodec struct{}

func (hostJSONCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// UnmarshalJSONArrayWithLimit decodes an array without materializing more than
// maxItems elements. It is intended for request DTO fields where a compact JSON
// array could otherwise expand into an unbounded number of Go objects.
func UnmarshalJSONArrayWithLimit[T any](data []byte, maxItems int) ([]T, error) {
	if maxItems <= 0 {
		return nil, errors.New("JSON array item limit must be positive")
	}
	decoder := stdjson.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := token.(stdjson.Delim)
	if !ok || delimiter != '[' {
		return nil, errors.New("JSON value must be an array")
	}
	items := make([]T, 0, min(maxItems, 8))
	for decoder.More() {
		if len(items) >= maxItems {
			return nil, fmt.Errorf("JSON array must not contain more than %d items", maxItems)
		}
		var item T
		if err := decoder.Decode(&item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return nil, errors.New("unexpected data after JSON array")
		}
		return nil, err
	}
	return items, nil
}

func (hostJSONCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

func (hostJSONCodec) UnmarshalNoCopy(data []byte, v any) error {
	return json.UnmarshalNoCopy(data, v)
}

func (hostJSONCodec) Decode(r io.Reader, v any) error {
	return json.NewDecoder(r).Decode(v)
}

func (hostJSONCodec) Valid(data []byte) bool {
	return json.Valid(data)
}

func init() {
	kitutil.SetCodec(hostJSONCodec{})
}

func Unmarshal(data []byte, v any) error {
	return kitutil.Unmarshal(data, v)
}

// UnmarshalNoCopy borrows strings and raw JSON from data. Keep data and borrowed
// raw JSON immutable while decoded values are in use.
func UnmarshalNoCopy(data []byte, v any) error {
	return kitutil.UnmarshalNoCopy(data, v)
}

func UnmarshalJsonStr(data string, v any) error {
	return kitutil.UnmarshalJsonStr(data, v)
}

func DecodeJson(reader io.Reader, v any) error {
	return kitutil.DecodeJson(reader, v)
}

// DecodeJsonBody reads one JSON value and requires EOF after trailing whitespace.
// Seekable readers let the decoder process large values through a bounded window.
func DecodeJsonBody(reader io.Reader, v any) error {
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(v); err != nil {
		return err
	}
	var extra struct{}
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("multiple JSON values in request body")
	}
	return nil
}

// DecodeJsonWithValidation decodes JSON and applies Gin's configured binding-tag
// validator, including binding:"required" and any registered custom validators.
func DecodeJsonWithValidation(reader io.Reader, v any) error {
	if err := DecodeJson(reader, v); err != nil {
		return err
	}
	if binding.Validator == nil {
		return nil
	}
	return binding.Validator.ValidateStruct(v)
}

func Marshal(v any) ([]byte, error) {
	return kitutil.Marshal(v)
}

// Valid reports whether data encodes a single JSON value using the host codec.
func Valid(data []byte) bool {
	return kitutil.Valid(data)
}

func IndentJson(data []byte) ([]byte, error) {
	var buffer bytes.Buffer
	if err := json.Indent(&buffer, data, "", "  "); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func GetJsonType(data RawMessage) string {
	return kitutil.GetJsonType(data)
}

// JsonRawMessageToString returns JSON strings as their decoded value and other JSON values as raw text.
func JsonRawMessageToString(data RawMessage) string {
	return kitutil.JsonRawMessageToString(data)
}
