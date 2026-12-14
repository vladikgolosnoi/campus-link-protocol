package main

import (
	"fmt"
	"os"

	"campus-protocol/audio"
)

func main() {
	if len(os.Args) != 2 { panic("usage: verify_android_opus <packet.bin>") }
	packet, err := os.ReadFile(os.Args[1])
	if err != nil { panic(err) }
	decoder, err := audio.NewOpusDecoderForProfile(audio.OpusFullband48k)
	if err != nil { panic(err) }
	pcm, err := decoder.Decode(packet)
	if err != nil { panic(err) }
	if len(pcm) != 960*2 { panic(fmt.Sprintf("decoded %d PCM bytes, want %d", len(pcm), 960*2)) }
	active := false
	for i := 0; i+1 < len(pcm); i += 2 { if pcm[i] != 0 || pcm[i+1] != 0 { active = true; break } }
	if !active { panic("Go decoded a silent frame from the Android Opus packet") }
	fmt.Println("Opus interop passed: Go decoded the Android 48 kHz mono frame.")
}
