package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

func DecodeJSONWithNumbers[T any](raw []byte) (T, error) {
	var value T
	err := UnmarshalWithNumbers(raw, &value)
	return value, err
}

func UnmarshalWithNumbers[T any](raw []byte, target *T) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected a single JSON value")
	}
	return nil
}
