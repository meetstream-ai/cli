// Package localvoice runs MIA's ears, brain and voice on this computer for
// all-local bots (MS-2373): meeting audio arrives on the relay's media leg,
// is cut into utterances (VAD), transcribed (whisper.cpp's whisper-server),
// answered (the agent CLI through the local bridge, or Ollama) and spoken
// (Piper), and the speech goes back on the same leg. Every engine is a local
// process reached over loopback or a pipe, so the CLI stays pure Go.
package localvoice

import (
	"bytes"
	"encoding/binary"
	"math"
	"time"
)

const (
	frameLiveAudio = 0x04
	framePlayAudio = 0x02
	sttRate        = 16000
	vadFrame       = sttRate / 50 // 20 ms
)

// LiveAudio is one bot audio frame: rate, channels, the active speaker and PCM.
type LiveAudio struct {
	Rate, Channels         int
	SpeakerID, SpeakerName string
	PCM                    []int16
}

// ParseLiveAudio reads `0x04 | u32 rate | u8 ch | u16 n | id | u16 n | name | PCM s16le`.
func ParseLiveAudio(b []byte) (LiveAudio, bool) {
	if len(b) < 10 || b[0] != frameLiveAudio {
		return LiveAudio{}, false
	}
	a := LiveAudio{Rate: int(binary.LittleEndian.Uint32(b[1:5])), Channels: int(b[5])}
	off := 6
	var fields [2]string
	for i := range fields {
		if len(b) < off+2 {
			return LiveAudio{}, false
		}
		n := int(binary.LittleEndian.Uint16(b[off:]))
		if len(b) < off+2+n {
			return LiveAudio{}, false
		}
		fields[i], off = string(b[off+2:off+2+n]), off+2+n
	}
	a.SpeakerID, a.SpeakerName = fields[0], fields[1]
	pcm := b[off:]
	if a.Rate < 8000 || a.Rate > 48000 || (a.Channels != 1 && a.Channels != 2) || len(pcm)%(2*a.Channels) != 0 {
		return LiveAudio{}, false
	}
	a.PCM = make([]int16, len(pcm)/2)
	for i := range a.PCM {
		a.PCM[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	return a, true
}

// PlayAudioFrame is `0x02 | u32 rate | u8 1 | PCM s16le`, the bot's play-audio frame.
func PlayAudioFrame(rate int, pcm []int16) []byte {
	b := make([]byte, 6+2*len(pcm))
	b[0] = framePlayAudio
	binary.LittleEndian.PutUint32(b[1:], uint32(rate))
	b[5] = 1
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[6+2*i:], uint16(s))
	}
	return b
}

// Mono averages interleaved channels.
func Mono(pcm []int16, channels int) []int16 {
	if channels <= 1 {
		return pcm
	}
	out := make([]int16, len(pcm)/channels)
	for i := range out {
		sum := 0
		for c := 0; c < channels; c++ {
			sum += int(pcm[i*channels+c])
		}
		out[i] = int16(sum / channels)
	}
	return out
}

// Resample converts mono PCM between rates by linear interpolation; good
// enough for speech to text, which band-limits to 8 kHz anyway.
func Resample(pcm []int16, from, to int) []int16 {
	if from == to || len(pcm) == 0 {
		return pcm
	}
	n := int(int64(len(pcm)) * int64(to) / int64(from))
	out := make([]int16, n)
	step := float64(from) / float64(to)
	for i := range out {
		pos := float64(i) * step
		j := int(pos)
		frac := pos - float64(j)
		a := float64(pcm[min(j, len(pcm)-1)])
		b := float64(pcm[min(j+1, len(pcm)-1)])
		out[i] = int16(a + (b-a)*frac)
	}
	return out
}

// WAV wraps mono 16-bit PCM in a RIFF header (whisper-server's input).
func WAV(pcm []int16, rate int) []byte {
	var b bytes.Buffer
	data := 2 * len(pcm)
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + data))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1))
	w(uint16(1))
	w(uint32(rate))
	w(uint32(rate * 2))
	w(uint16(2))
	w(uint16(16))
	b.WriteString("data")
	w(uint32(data))
	w(pcm)
	return b.Bytes()
}

func rms(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	sum := 0.0
	for _, s := range pcm {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(pcm)))
}

// VAD cuts 16 kHz mono audio into utterances with an adaptive energy gate:
// speech starts after 60 ms above the gate (with 200 ms of pre-roll) and ends
// after Silence below it. It is the barge-in detector too.
type VAD struct {
	Silence, MaxUtterance time.Duration
	floor                 float64
	buf, pre              []int16
	speaking              bool
	above, below          int
	pending               []int16
	speaker               string
}

// VADEvent: Start (speech began) or an utterance that just ended.
type VADEvent struct {
	Start     bool
	Utterance []int16
	Speaker   string
}

func NewVAD() *VAD {
	return &VAD{Silence: 500 * time.Millisecond, MaxUtterance: 30 * time.Second, floor: 100}
}

func (v *VAD) gate() float64 { return max(v.floor*3, 400) }

// Feed takes any amount of 16 kHz mono PCM and returns the events it caused.
func (v *VAD) Feed(pcm []int16, speaker string) []VADEvent {
	var events []VADEvent
	v.pending = append(v.pending, pcm...)
	silenceFrames := int(v.Silence / (20 * time.Millisecond))
	maxSamples := int(v.MaxUtterance.Seconds() * sttRate)
	for len(v.pending) >= vadFrame {
		f := v.pending[:vadFrame]
		v.pending = v.pending[vadFrame:]
		e := rms(f)
		loud := e > v.gate()
		if !loud {
			// Track the noise floor only on quiet frames, slowly.
			v.floor = 0.95*v.floor + 0.05*e
		}
		if !v.speaking {
			v.pre = append(v.pre, f...)
			if len(v.pre) > 10*vadFrame {
				v.pre = v.pre[len(v.pre)-10*vadFrame:]
			}
			if loud {
				v.above++
			} else {
				v.above = 0
			}
			if v.above >= 3 {
				v.speaking, v.below, v.speaker = true, 0, speaker
				v.buf = append([]int16(nil), v.pre...)
				v.pre = v.pre[:0]
				events = append(events, VADEvent{Start: true, Speaker: speaker})
			}
			continue
		}
		v.buf = append(v.buf, f...)
		if loud {
			v.below = 0
		} else {
			v.below++
		}
		if v.below >= silenceFrames || len(v.buf) >= maxSamples {
			events = append(events, VADEvent{Utterance: v.buf, Speaker: v.speaker})
			v.buf, v.speaking, v.above = nil, false, 0
		}
	}
	return events
}
