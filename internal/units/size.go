package units

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
)

const (
	decimalBase int64 = 1000
	binaryBase  int64 = 1024
)

type ByteSize int64

func (size *ByteSize) UnmarshalJSON(data []byte) error {
	if data[0] != '"' {
		return json.Unmarshal(data, (*int64)(size))
	}

	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}

	text = strings.ToLower(strings.TrimSpace(text))
	for _, suffix := range []string{"bytes", "byte", "b"} {
		if value, ok := strings.CutSuffix(text, suffix); ok {
			text = value
			break
		}
	}

	value, err := scaledSize(text, binaryBase)
	if err != nil {
		return fmt.Errorf("invalid byte size %s (use e.g. 256MiB or 1.5 GB): %w", data, err)
	}

	*size = ByteSize(value)
	return nil
}

type Count int

func (count *Count) UnmarshalJSON(data []byte) error {
	if data[0] != '"' {
		return json.Unmarshal(data, (*int)(count))
	}

	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}

	value, err := ParseCount(text)
	if err != nil {
		return err
	}

	*count = Count(value)
	return nil
}

func ParseCount(text string) (int, error) {
	value, err := scaledSize(strings.ToLower(strings.TrimSpace(text)), decimalBase)
	if err != nil || value > math.MaxInt {
		return 0, fmt.Errorf("expected a whole count such as 2000, 2k or 2Ki, got %q", text)
	}

	return int(value), nil
}

var sizePattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?|\.[0-9]+)\s*([kmgtpe]i?)?$`)

func scaledSize(text string, base int64) (int64, error) {
	const (
		prefixes  = "kmgtpe"
		maxDigits = 128
	)
	parts := sizePattern.FindStringSubmatch(text)
	if parts == nil || len(parts[1]) > maxDigits {
		return 0, errors.New("expected a number and an optional SI or IEC prefix")
	}

	factor := int64(1)
	if prefix := parts[2]; prefix != "" {
		if strings.HasSuffix(prefix, "i") {
			base = binaryBase
		}

		for range strings.IndexByte(prefixes, prefix[0]) + 1 {
			factor *= base
		}
	}

	amount, ok := new(big.Rat).SetString(parts[1])
	if !ok {
		return 0, errors.New("invalid decimal number")
	}

	amount.Mul(amount, new(big.Rat).SetInt64(factor))
	if !amount.IsInt() || !amount.Num().IsInt64() {
		return 0, errors.New("size must resolve to a whole number within int64 range")
	}

	return amount.Num().Int64(), nil
}
