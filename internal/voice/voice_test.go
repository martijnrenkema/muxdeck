package voice

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func TestParseUsers(t *testing.T) {
	dump := `[
	 {"id":30,"type":"PipeWire:Interface:Client","info":{"props":{"pipewire.sec.pid":4242}}},
	 {"id":31,"type":"PipeWire:Interface:Client","info":{"props":{"pipewire.sec.pid":99}}},
	 {"id":32,"type":"PipeWire:Interface:Client","info":null},
	 {"id":40,"type":"PipeWire:Interface:Node","info":{"props":{"node.name":"md-mic","client.id":31}}},
	 {"id":41,"type":"PipeWire:Interface:Node","info":{"props":{"node.name":"md-speaker","client.id":31}}},
	 {"id":42,"type":"PipeWire:Interface:Node","info":{"props":{"node.name":"other-mic","client.id":31}}},
	 {"id":50,"type":"PipeWire:Interface:Node","info":{"props":{"node.name":"alsa_capture.claude","client.id":30}}},
	 {"id":51,"type":"PipeWire:Interface:Node","info":{"props":{"node.name":"alsa_playback.claude","client.id":30}}},
	 {"id":60,"type":"PipeWire:Interface:Link","info":{"output-node-id":40,"input-node-id":50,"props":{}}},
	 {"id":61,"type":"PipeWire:Interface:Link","info":{"output-node-id":51,"input-node-id":41,"props":{}}},
	 {"id":62,"type":"PipeWire:Interface:Link","info":{"output-node-id":42,"input-node-id":51,"props":{}}}
	]`
	got, err := parseUsers([]byte(dump), "md")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[4242] != (Use{Mic: true, Speaker: true}) {
		t.Fatalf("users = %v", got)
	}
	if got, _ := parseUsers([]byte(dump), "absent"); len(got) != 0 {
		t.Fatalf("users of devices that are not there = %v", got)
	}
}

func frame(v int16) []byte {
	b := make([]byte, FrameBytes)
	for i := 0; i < len(b); i += 2 {
		binary.LittleEndian.PutUint16(b[i:], uint16(v))
	}
	return b
}

func TestQueueKeepsOrderAcrossOddSizes(t *testing.T) {
	var q queue
	all := append(frame(1000), frame(2000)...)
	q.push(all[:100])
	q.push(all[100:1500])
	q.push(all[1500:])
	if !bytes.Equal(q.next(), frame(1000)) || !bytes.Equal(q.next(), frame(2000)) {
		t.Fatal("frames came out changed")
	}
}

// After a stall everything arrives at once: speech is kept, pauses are not.
func TestQueueShortensPausesOnly(t *testing.T) {
	var q queue
	for i := 0; i < 20; i++ {
		q.push(frame(5000))
		q.push(frame(3))
	}
	loud, still := 0, 0
	for _, f := range q.frames {
		if quiet(f) {
			still++
		} else {
			loud++
		}
	}
	if loud != 20 || still > queueTrim {
		t.Fatalf("%d loud and %d quiet frames left", loud, still)
	}
	for i := 0; i < 2*queueMax; i++ {
		q.push(frame(5000))
	}
	if len(q.frames) != queueMax {
		t.Fatalf("backlog of %d frames", len(q.frames))
	}
}

func TestQueueSilence(t *testing.T) {
	var q queue
	began := time.Now()
	if !quiet(q.next()) || time.Since(began) > 10*time.Millisecond {
		t.Fatal("an unfed queue must give silence at once")
	}
	q.push(frame(5000))
	q.next()
	go func() {
		time.Sleep(5 * time.Millisecond)
		q.push(frame(6000))
	}()
	// The wake-up of the first push may still be there: one early silence.
	if !bytes.Equal(q.next(), frame(6000)) && !bytes.Equal(q.next(), frame(6000)) {
		t.Fatal("a frame that was a little late was skipped")
	}
	q.push(frame(5000))
	q.flush()
	if !quiet(q.next()) {
		t.Fatal("flush left audio behind")
	}
}
