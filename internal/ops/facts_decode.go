package ops

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrSchema reports an answer that names a schema other than the one asked for.
var ErrSchema = errors.New("ops: not a v1 answer")

// DecodeFacts decodes a v1 answer, ignoring fields a later v1 release added.
func DecodeFacts(b []byte) (Facts, error) {
	var f Facts
	if err := decode(b, &f, &f.Schema, FactsV1); err != nil {
		return Facts{}, err
	}
	return f, nil
}

// DecodePGFacts decodes a facts-pg/v1 answer, ignoring fields a later v1 release added.
func DecodePGFacts(b []byte) (PGFacts, error) {
	var p PGFacts
	if err := decode(b, &p, &p.Schema, PGFactsV1); err != nil {
		return PGFacts{}, err
	}
	return p, nil
}

func decode(b []byte, v any, schema *string, want string) error {
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("ops: %s: %w", want, err)
	}
	if *schema != want {
		return fmt.Errorf("%w: schema %q, not %q", ErrSchema, *schema, want)
	}
	return nil
}
