package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"

	"campus-protocol/audio"
)

func main() {
	pcm := make([]byte, 960*2)
	for i := 0; i < 960; i++ {
		sample := int16(math.Sin(2*math.Pi*440*float64(i)/48000) * 9000)
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	encoder, err := audio.NewOpusEncoderForProfile(audio.OpusFullband48k)
	if err != nil { panic(err) }
	packet, err := encoder.EncodePCM16LE(pcm)
	if err != nil { panic(err) }
	fmt.Print(hex.EncodeToString(packet))
}
