package config

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

type Retention struct {
	Enabled        bool
	Interval       time.Duration
	Investigations time.Duration
	Conversations  time.Duration
	BatchSize      int
}

type yamlRetention struct {
	Enabled        *bool   `yaml:"enabled"`
	Interval       *string `yaml:"interval"`
	Investigations *string `yaml:"investigations"`
	Conversations  *string `yaml:"conversations"`
	BatchSize      *int    `yaml:"batch_size"`
}

var retentionDays = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?d$`)

func loadRetention(file *configFile) (Retention, error) {
	cfg := Retention{Interval: 24 * time.Hour, Investigations: 90 * 24 * time.Hour, Conversations: 90 * 24 * time.Hour, BatchSize: 100}
	if file == nil {
		return cfg, nil
	}
	raw := file.Retention
	cfg.Enabled = valueOr(raw.Enabled, cfg.Enabled)
	cfg.BatchSize = valueOr(raw.BatchSize, cfg.BatchSize)
	for _, field := range []struct {
		name string
		raw  *string
		dst  *time.Duration
	}{
		{"interval", raw.Interval, &cfg.Interval},
		{"investigations", raw.Investigations, &cfg.Investigations},
		{"conversations", raw.Conversations, &cfg.Conversations},
	} {
		if field.raw == nil {
			continue
		}
		value := *field.raw
		var d time.Duration
		var err error
		if retentionDays.MatchString(value) {
			// Parse the number of days as hours first, then scale with an
			// explicit overflow check. A day is always exactly 24 hours.
			d, err = time.ParseDuration(strings.TrimSuffix(value, "d") + "h")
			if err == nil && d <= time.Duration(1<<63-1)/24 {
				d *= 24
			} else {
				err = fmt.Errorf("day duration out of range")
			}
		} else {
			d, err = time.ParseDuration(value)
		}
		if err != nil {
			return Retention{}, fmt.Errorf("retention.%s: invalid duration %q", field.name, value)
		}
		// Do not allow an explicitly positive but unrepresentable value to
		// silently disable a category.
		if d == 0 && strings.ContainsAny(value, "123456789") {
			return Retention{}, fmt.Errorf("retention.%s: duration %q rounds to zero", field.name, value)
		}
		*field.dst = d
	}
	return cfg, nil
}

func (r Retention) Validate() error {
	if r.Interval <= 0 {
		return fmt.Errorf("retention.interval must be positive")
	}
	if r.Investigations < 0 {
		return fmt.Errorf("retention.investigations cannot be negative (use 0 to disable)")
	}
	if r.Conversations < 0 {
		return fmt.Errorf("retention.conversations cannot be negative (use 0 to disable)")
	}
	if r.BatchSize < 1 || r.BatchSize > 1000 {
		return fmt.Errorf("retention.batch_size must be between 1 and 1000")
	}
	return nil
}

type RetentionSettings struct {
	Enabled        bool   `json:"enabled"`
	Interval       string `json:"interval"`
	Investigations string `json:"investigations"`
	Conversations  string `json:"conversations"`
	BatchSize      int    `json:"batch_size"`
}

func (r Retention) Settings() RetentionSettings {
	return RetentionSettings{r.Enabled, r.Interval.String(), r.Investigations.String(), r.Conversations.String(), r.BatchSize}
}
