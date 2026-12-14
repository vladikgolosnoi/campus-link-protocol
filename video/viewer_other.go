//go:build !windows

package video

import (
	"errors"
	"image"
)

type RemoteViewer struct{}

func NewRemoteViewer(string) (*RemoteViewer, error) {
	return nil, errors.New("CLP video viewer currently requires Windows")
}
func (*RemoteViewer) UpdateJPEG([]byte, uint16, uint16) error { return nil }
func (*RemoteViewer) UpdateImage(image.Image) error           { return nil }
func (*RemoteViewer) Close()                                  {}
