package config

import (
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
)

type (
	optionalDurationFlag = cli.FlagBase[time.Duration, cli.NoConfig, optionalDurationValue]
	optionalIntFlag      = cli.FlagBase[int, cli.NoConfig, optionalIntValue]
	optionalFloatFlag    = cli.FlagBase[float64, cli.NoConfig, optionalFloatValue]
)

// ParseOptionalDuration parses a Go duration string, accepting "off" (case-insensitive) as 0.
func ParseOptionalDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "off") {
		return 0, nil
	}
	return time.ParseDuration(s)
}

// ParseOptionalInt parses an integer string, accepting "off" or "default" (case-insensitive) as 0.
func ParseOptionalInt(s string) (int, error) {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "off") || strings.EqualFold(s, "default") {
		return 0, nil
	}
	return strconv.Atoi(s)
}

// ParseOptionalFloat parses a float64 string, accepting "off" or "default" (case-insensitive) as 0.
func ParseOptionalFloat(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "off") || strings.EqualFold(s, "default") {
		return 0, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	if v == 0 {
		v = 0 // normalize -0.0
	}
	return v, nil
}

type optionalDurationValue time.Duration

func (d optionalDurationValue) Create(val time.Duration, p *time.Duration, _ cli.NoConfig) cli.Value {
	*p = val
	return (*optionalDurationValue)(p)
}

func (d optionalDurationValue) ToString(val time.Duration) string {
	if val == 0 {
		return "off"
	}
	return val.String()
}

func (d *optionalDurationValue) Set(s string) error {
	v, err := ParseOptionalDuration(s)
	if err != nil {
		return err
	}
	*d = optionalDurationValue(v)
	return nil
}

func (d *optionalDurationValue) Get() any { return time.Duration(*d) }

func (d *optionalDurationValue) String() string {
	return d.ToString(time.Duration(*d))
}

type optionalIntValue int

func (v optionalIntValue) Create(val int, p *int, _ cli.NoConfig) cli.Value {
	*p = val
	return (*optionalIntValue)(p)
}

func (v optionalIntValue) ToString(val int) string {
	if val == 0 {
		return "default"
	}
	return strconv.Itoa(val)
}

func (v *optionalIntValue) Set(s string) error {
	n, err := ParseOptionalInt(s)
	if err != nil {
		return err
	}
	*v = optionalIntValue(n)
	return nil
}

func (v *optionalIntValue) Get() any { return int(*v) }

func (v *optionalIntValue) String() string {
	return v.ToString(int(*v))
}

type optionalFloatValue float64

func (v optionalFloatValue) Create(val float64, p *float64, _ cli.NoConfig) cli.Value {
	*p = val
	return (*optionalFloatValue)(p)
}

func (v optionalFloatValue) ToString(val float64) string {
	if val == 0 {
		return "default"
	}
	return strconv.FormatFloat(val, 'g', -1, 64)
}

func (v *optionalFloatValue) Set(s string) error {
	f, err := ParseOptionalFloat(s)
	if err != nil {
		return err
	}
	*v = optionalFloatValue(f)
	return nil
}

func (v *optionalFloatValue) Get() any { return float64(*v) }

func (v *optionalFloatValue) String() string {
	return v.ToString(float64(*v))
}
