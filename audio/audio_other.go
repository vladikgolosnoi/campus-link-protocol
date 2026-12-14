//go:build !windows

package audio

import (
	"context"
	"errors"
)

type Device struct {
	Direction string
	Index     int
	Name      string
	Channels  int
}

var ErrPlatform = errors.New("native audio adapter is not implemented for this platform")

func Capture(context.Context, chan<- []byte, int) error                  { return ErrPlatform }
func CaptureAtSampleRate(context.Context, chan<- []byte, int, int) error { return ErrPlatform }

type Player struct{}

func NewPlayer(int) (*Player, error)                  { return nil, ErrPlatform }
func NewPlayerAtSampleRate(int, int) (*Player, error) { return nil, ErrPlatform }
func (*Player) Play([]byte) error                     { return ErrPlatform }
func (*Player) Close() error                          { return nil }
func Devices() ([]Device, error)                      { return nil, ErrPlatform }
