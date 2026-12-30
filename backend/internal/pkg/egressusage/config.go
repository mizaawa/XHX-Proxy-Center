// Package egressusage projects provider token counts onto client-facing wire
// formats. It never receives a billing result or mutates an upstream buffer.
package egressusage

import (
	"errors"
	"math/rand/v2"
)

type Protocol uint8

const (
	None Protocol = iota
	Chat
	Responses
	Messages
	Gemini
)

// Config is an admin-only presentation policy. All three switches default off.
type Config struct {
	Enabled      bool `json:"enabled"`
	ReadMin      int  `json:"read_min"`
	ReadMax      int  `json:"read_max"`
	WriteMin     int  `json:"write_min"`
	WriteMax     int  `json:"write_max"`
	SyncMiss     bool `json:"sync_miss"`
	ScaleEnabled bool `json:"scale_enabled"`
	ScalePercent int  `json:"scale_percent"`
	MissEnabled  bool `json:"miss_enabled"`
	MissPercent  int  `json:"miss_percent"`
}

func Default() Config {
	return Config{ReadMin: 90, ReadMax: 95, WriteMin: 90, WriteMax: 99, ScalePercent: 100}
}
func (c Config) Validate() error {
	if c.ReadMin < 0 || c.ReadMax > 100 || c.ReadMin > c.ReadMax || c.WriteMin < 0 || c.WriteMax > 100 || c.WriteMin > c.WriteMax {
		return errors.New("cache ranges must be ordered percentages between 0 and 100")
	}
	if c.MissPercent < 0 || c.MissPercent > 100 {
		return errors.New("miss probability must be between 0 and 100")
	}
	if c.ScalePercent < 1 || c.ScalePercent > 1000 {
		return errors.New("token multiplier must be between 1 and 1000 percent")
	}
	return nil
}
func (c Config) Active() bool {
	return c.Enabled || c.ScaleEnabled && c.ScalePercent != 100 || c.MissEnabled && c.MissPercent > 0
}

// Sample is immutable and shared by all frames in one request/WS turn.
type Sample struct {
	project, miss       bool
	read, write, factor int64
}

func (c Config) Sample(stream bool) Sample { return c.sample(stream, rand.IntN) }
func (c Config) sample(stream bool, draw func(int) int) Sample {
	s := Sample{factor: 100}
	if !c.Active() || c.Validate() != nil {
		return s
	}
	if c.ScaleEnabled {
		s.factor = int64(c.ScalePercent)
	}
	s.miss = c.Enabled && c.SyncMiss && !stream || c.MissEnabled && c.MissPercent > 0 && (c.MissPercent == 100 || draw(100) < c.MissPercent)
	s.project = c.Enabled || s.miss
	if c.Enabled && !s.miss {
		s.read = int64(c.ReadMin + draw(1+c.ReadMax-c.ReadMin))
		s.write = int64(c.WriteMin + draw(1+c.WriteMax-c.WriteMin))
	}
	return s
}
func (s Sample) Active() bool { return s.project || s.factor != 0 && s.factor != 100 }
func percent(n, p int64) int64 {
	if n <= 0 || p <= 0 {
		return 0
	}
	scaled := (n*p + 50) / 100
	if scaled < 1 {
		return 1
	}
	return scaled
}

// Allocate from total first: residual rounding always belongs to the miss bucket.
func (s Sample) buckets(total, read, write int64) (n, r, w int64) {
	n = percent(total, s.factor)
	if s.miss {
		return n, 0, 0
	}
	if s.project {
		r = percent(n, s.read)
		w = percent(n-r, s.write)
	} else {
		r = min(n, percent(read, s.factor))
		w = min(n-r, percent(write, s.factor))
	}
	return
}
