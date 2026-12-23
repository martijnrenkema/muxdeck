// Package voice gives this machine a microphone and a speaker that are really
// a browser's. Claude Code's /voice records from the default ALSA device and
// its calls play on it too, and a headless box has neither.
//
// Both are pw-cat processes that present themselves to PipeWire as a source
// and a sink, with a pipe on the other end. PipeWire only runs them while a
// program uses them, so the pipes say when that is: the microphone's takes
// data, the speaker's gives some. Until then nothing here does any work.
package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// Audio is 16-bit little-endian mono at this rate, both ways.
const (
	Rate       = 24000
	FrameBytes = Rate / 50 * 2 // 20 ms
	frameTime  = 20 * time.Millisecond
)

const (
	// A device whose pipe stood still this long is no longer in use.
	idleAfter = 400 * time.Millisecond
	// How often to look again who is using them, while anyone is.
	lookEvery = 2 * time.Second
)

// Use is what a process has open.
type Use struct{ Mic, Speaker bool }

// Devices is the pair. Create it with New, then Start.
type Devices struct {
	name string
	// OnChange gets the processes using the devices, by pid, whenever that
	// changes. OnSpeaker gets every frame played. Set both before Start.
	OnChange  func(map[int]Use)
	OnSpeaker func([]byte)

	in   queue
	poke chan struct{}

	mu    sync.Mutex
	micAt time.Time
	spkAt time.Time
}

// New prepares devices called <name>-mic and <name>-speaker. It fails where
// they cannot exist: not Linux, or no PipeWire tools.
func New(name string) (*Devices, error) {
	if !supported {
		return nil, fmt.Errorf("voice needs PipeWire on Linux")
	}
	for _, tool := range []string{"pw-cat", "pw-dump"} {
		if _, err := exec.LookPath(tool); err != nil {
			return nil, fmt.Errorf("voice needs %s (package pipewire-bin)", tool)
		}
	}
	return &Devices{name: name, poke: make(chan struct{}, 1)}, nil
}

// Start runs the devices for as long as the daemon lives.
func (d *Devices) Start() {
	go d.keep("microphone", d.runMic)
	go d.keep("speaker", d.runSpeaker)
	go d.watch()
}

// Mic queues audio for whoever records.
func (d *Devices) Mic(pcm []byte) { d.in.push(pcm) }

// Flush drops queued audio, so a new recording does not start with the end
// of the previous one.
func (d *Devices) Flush() { d.in.flush() }

// keep restarts a device for as long as the daemon runs: PipeWire restarts
// on an update and may not be up yet when the machine boots.
func (d *Devices) keep(what string, run func() error) {
	wait, down := time.Second, false
	for {
		began := time.Now()
		err := run()
		if time.Since(began) > time.Minute {
			wait, down = time.Second, false
		}
		if !down {
			log.Printf("voice: %s stopped, starting it again: %v", what, err)
			down = true
		}
		time.Sleep(wait)
		wait = min(2*wait, time.Minute)
	}
}

// props are the PipeWire properties of a device. The priorities are below
// those of any real hardware: on a machine with a microphone of its own,
// that one stays the default.
func (d *Devices) props(class, suffix string, priority int) string {
	return fmt.Sprintf(`{ media.class=%s node.name="%s-%s" node.description="muxdeck %s" priority.session=%d }`,
		class, d.name, suffix, suffix, priority)
}

func (d *Devices) command(mode, props string) *exec.Cmd {
	return exec.Command("pw-cat", mode, "--raw", "--rate", strconv.Itoa(Rate), "--channels", "1",
		"--format", "s16", "--latency", "20ms", "--target", "0", "-P", props, "-")
}

func (d *Devices) runMic() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer w.Close()
	cmd := d.command("--playback", d.props("Audio/Source", "mic", 20))
	cmd.Stdin = r
	return child(cmd, r, func() {
		// The pipe is the delay between speaking and being heard.
		shrinkPipe(w)
		for {
			if _, err := w.Write(d.in.next()); err != nil {
				return
			}
			d.touch(&d.micAt)
		}
	})
}

func (d *Devices) runSpeaker() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd := d.command("--record", d.props("Audio/Sink", "speaker", 10))
	cmd.Stdout = w
	return child(cmd, w, func() {
		shrinkPipe(r)
		for {
			frame := make([]byte, FrameBytes)
			if _, err := io.ReadFull(r, frame); err != nil {
				return
			}
			d.touch(&d.spkAt)
			if d.OnSpeaker != nil {
				d.OnSpeaker(frame)
			}
		}
	})
}

// child runs cmd with pump beside it, until the process ends. theirs is the
// end of the pipe the process holds.
func child(cmd *exec.Cmd, theirs *os.File, pump func()) error {
	err := startTied(cmd)
	theirs.Close()
	if err != nil {
		return err
	}
	go pump()
	return cmd.Wait()
}

// touch notes that a device is running, and wakes watch when it was not.
func (d *Devices) touch(at *time.Time) {
	now := time.Now()
	d.mu.Lock()
	started := now.Sub(*at) > idleAfter
	*at = now
	d.mu.Unlock()
	if started {
		select {
		case d.poke <- struct{}{}:
		default:
		}
	}
}

func (d *Devices) active() (mic, spk bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	return now.Sub(d.micAt) < idleAfter, now.Sub(d.spkAt) < idleAfter
}

// watch turns "a device is running" into "these processes use it". Something
// other than Claude can keep one running (a volume panel with a level meter),
// so it looks again now and then for as long as one is.
func (d *Devices) watch() {
	last := map[int]Use{}
	for range d.poke {
		var mic, spk bool
		var look time.Time // when to run pw-dump next
		retries := 0
		for {
			m, s := d.active()
			if m && !mic || s && !spk {
				retries = 6
			}
			if m != mic || s != spk {
				look = time.Time{}
			}
			mic, spk = m, s
			if (mic || spk) && time.Now().Before(look) {
				time.Sleep(40 * time.Millisecond)
				continue
			}
			users := map[int]Use{}
			if mic || spk {
				all, err := d.users()
				if err != nil {
					log.Printf("voice: pw-dump: %v", err)
					all = last
				}
				var seen Use
				for pid, u := range all {
					u.Mic, u.Speaker = u.Mic && mic, u.Speaker && spk
					if u != (Use{}) {
						users[pid] = u
					}
					seen.Mic, seen.Speaker = seen.Mic || u.Mic, seen.Speaker || u.Speaker
				}
				// A stream can be running before its link shows.
				if seen != (Use{mic, spk}) && retries > 0 {
					retries--
					look = time.Now().Add(80 * time.Millisecond)
				} else {
					look = time.Now().Add(lookEvery)
				}
			}
			if !maps.Equal(users, last) {
				last = users
				if d.OnChange != nil {
					d.OnChange(maps.Clone(users))
				}
			}
			if !mic && !spk {
				break
			}
		}
	}
}

func (d *Devices) users() (map[int]Use, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "pw-dump").Output()
	if err != nil {
		return nil, err
	}
	return parseUsers(out, d.name)
}

// parseUsers finds the processes linked to the devices in pw-dump's output.
// The pid is the one PipeWire read from the client's socket, not the one the
// client says it has.
func parseUsers(dump []byte, name string) (map[int]Use, error) {
	var objects []struct {
		ID   int    `json:"id"`
		Type string `json:"type"`
		Info *struct {
			Out   int                        `json:"output-node-id"`
			In    int                        `json:"input-node-id"`
			Props map[string]json.RawMessage `json:"props"`
		} `json:"info"`
	}
	if err := json.Unmarshal(dump, &objects); err != nil {
		return nil, err
	}
	number := func(raw json.RawMessage) int {
		n, _ := strconv.Atoi(string(raw))
		return n
	}
	var mic, speaker = -1, -1
	client, pid := map[int]int{}, map[int]int{}
	for _, o := range objects {
		if o.Info == nil {
			continue
		}
		switch o.Type {
		case "PipeWire:Interface:Node":
			var n string
			json.Unmarshal(o.Info.Props["node.name"], &n)
			switch n {
			case name + "-mic":
				mic = o.ID
			case name + "-speaker":
				speaker = o.ID
			}
			client[o.ID] = number(o.Info.Props["client.id"])
		case "PipeWire:Interface:Client":
			pid[o.ID] = number(o.Info.Props["pipewire.sec.pid"])
		}
	}
	users := map[int]Use{}
	for _, o := range objects {
		if o.Type != "PipeWire:Interface:Link" || o.Info == nil {
			continue
		}
		if o.Info.Out == mic {
			if p := pid[client[o.Info.In]]; p > 1 {
				u := users[p]
				u.Mic = true
				users[p] = u
			}
		}
		if o.Info.In == speaker {
			if p := pid[client[o.Info.Out]]; p > 1 {
				u := users[p]
				u.Speaker = true
				users[p] = u
			}
		}
	}
	return users, nil
}

// --- the microphone's queue ---

const (
	// Past this backlog, quiet frames are skipped: a connection that stalled
	// delivers everything at once, and pauses are where the delay can be won
	// back without losing a syllable.
	queueTrim = 6 // frames
	queueMax  = 150
	// Peak of a frame that counts as quiet (about -40 dB).
	quietPeak = 330
)

type queue struct {
	mu     sync.Mutex
	frames [][]byte
	rest   []byte
	fedAt  time.Time
	wake   chan struct{}
}

var silence = make([]byte, FrameBytes)

func (q *queue) signal() chan struct{} {
	if q.wake == nil {
		q.wake = make(chan struct{}, 1)
	}
	return q.wake
}

func (q *queue) push(pcm []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.fedAt = time.Now()
	q.rest = append(q.rest, pcm...)
	for len(q.rest) >= FrameBytes {
		f := append([]byte(nil), q.rest[:FrameBytes]...)
		q.rest = q.rest[FrameBytes:]
		if len(q.frames) >= queueTrim && quiet(f) {
			continue
		}
		if len(q.frames) >= queueMax {
			q.frames = q.frames[1:]
		}
		q.frames = append(q.frames, f)
	}
	select {
	case q.signal() <- struct{}{}:
	default:
	}
}

func (q *queue) flush() {
	q.mu.Lock()
	q.frames, q.rest = nil, nil
	q.mu.Unlock()
}

func (q *queue) pop() (frame []byte, wake chan struct{}, fed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) > 0 {
		frame = q.frames[0]
		q.frames = q.frames[1:]
	}
	return frame, q.signal(), time.Since(q.fedAt) < time.Second
}

// next is the next frame to record: what was queued, or silence. While audio
// is coming in it waits a moment for a late frame first.
func (q *queue) next() []byte {
	frame, wake, fed := q.pop()
	if frame == nil && fed {
		select {
		case <-wake:
		case <-time.After(frameTime):
		}
		frame, _, _ = q.pop()
	}
	if frame == nil {
		return silence
	}
	return frame
}

func quiet(frame []byte) bool {
	for i := 0; i+1 < len(frame); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(frame[i:])); v > quietPeak || v < -quietPeak {
			return false
		}
	}
	return true
}
