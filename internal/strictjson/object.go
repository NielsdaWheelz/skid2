// Package strictjson decodes JSON objects with exact, unique field names.
package strictjson

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Object consumes a map of allowed names to decode destinations.
func Object(r io.Reader, fields map[string]any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("expected JSON object")
	}
	for d.More() {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		name := tok.(string)
		dst, ok := fields[name]
		if !ok {
			return fmt.Errorf("unknown field %q", name)
		}
		if dst == nil {
			return fmt.Errorf("duplicate field %q", name)
		}
		if err := d.Decode(dst); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		fields[name] = nil
	}
	if _, err := d.Token(); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}
