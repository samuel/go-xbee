package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBootloader implements bootloaderPort with the Ember and Gecko
// bootloader conversation.
type fakeBootloader struct {
	mu      sync.Mutex
	entered bool // serve the bootloader menu
	breakOn bool
	breaks  int // completed break cycles
	dtr     bool
	rts     bool

	rxQueue     []byte
	deadline    time.Time
	seq         byte
	image       []byte
	blockWrites int
	eots        int
	ran         bool

	uploadStarted bool
	sawData       bool
	nakOnce       bool
	canOnce       bool
}

func (f *fakeBootloader) Read(p []byte) (int, error) {
	for {
		f.mu.Lock()
		if len(f.rxQueue) > 0 {
			n := copy(p, f.rxQueue)
			f.rxQueue = f.rxQueue[n:]
			f.mu.Unlock()
			return n, nil
		}
		if f.uploadStarted && !f.sawData {
			// The bootloader polls 'C' until the first block arrives, at
			// most until the read deadline like a real port.
			deadline := f.deadline
			f.mu.Unlock()
			if !deadline.IsZero() && !time.Now().Before(deadline) {
				return 0, os.ErrDeadlineExceeded
			}
			time.Sleep(time.Millisecond)
			p[0] = xmodemReady
			return 1, nil
		}
		deadline := f.deadline
		f.mu.Unlock()
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			time.Sleep(min(remaining, 5*time.Millisecond))
			continue
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *fakeBootloader) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(p) == 3+xmodemBlockSize+2 && p[0] == xmodemSOH {
		// The bootloader stops polling once data flows.
		f.rxQueue = nil
		f.sawData = true
		f.blockWrites++
		if f.canOnce && f.blockWrites == 1 {
			f.canOnce = false
			f.rxQueue = append(f.rxQueue, xmodemCAN)
			return len(p), nil
		}
		if f.nakOnce && f.blockWrites == 1 {
			f.nakOnce = false
			f.rxQueue = append(f.rxQueue, xmodemNAK)
			return len(p), nil
		}
		if p[1] != f.seq || p[2] != ^p[1] {
			f.rxQueue = append(f.rxQueue, xmodemNAK)
			return len(p), nil
		}
		var block [xmodemBlockSize]byte
		copy(block[:], p[3:3+xmodemBlockSize])
		if binary.BigEndian.Uint16(p[3+xmodemBlockSize:]) != crc16CCITT(block[:]) {
			f.rxQueue = append(f.rxQueue, xmodemNAK)
			return len(p), nil
		}
		f.image = append(f.image, block[:]...)
		f.seq++
		f.rxQueue = append(f.rxQueue, xmodemACK)
		return len(p), nil
	}
	if len(p) == 1 {
		switch p[0] {
		case '\n', '\r':
			if f.entered {
				f.rxQueue = append(f.rxQueue, "1. upload gbl\r\n2. run\r\nBL > "...)
			}
		case '1':
			f.uploadStarted = true
		case '2':
			f.ran = true
			f.rxQueue = append(f.rxQueue, '2')
		case xmodemEOT:
			f.eots++
			f.rxQueue = append(f.rxQueue, xmodemACK)
		}
	}
	return len(p), nil
}

func (f *fakeBootloader) ResetInput() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rxQueue = nil
	return nil
}

func (f *fakeBootloader) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deadline = t
	return nil
}

func (f *fakeBootloader) SetBreak(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.breakOn && !on {
		f.breaks++
		// The module booted into the bootloader during the break.
		f.entered = true
	}
	f.breakOn = on
	return nil
}

func (f *fakeBootloader) SetDTR(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dtr = on
	return nil
}

func (f *fakeBootloader) SetRTS(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rts = on
	return nil
}

func (f *fakeBootloader) Close() error { return nil }

// shortenBootloaderTimings reduces the entry and probe waits so tests run
// quickly.
func shortenBootloaderTimings(t *testing.T) {
	t.Helper()
	oldBreak := breakResetDuration
	oldEntry := bootloaderEntryTimeout
	oldProbe := bootloaderProbeTimeout
	oldSettle := bootloaderSettleWait
	breakResetDuration = 5 * time.Millisecond
	bootloaderEntryTimeout = time.Second
	bootloaderProbeTimeout = 5 * time.Millisecond
	bootloaderSettleWait = time.Millisecond
	t.Cleanup(func() {
		breakResetDuration = oldBreak
		bootloaderEntryTimeout = oldEntry
		bootloaderProbeTimeout = oldProbe
		bootloaderSettleWait = oldSettle
	})
}

func TestCRC16CCITT(t *testing.T) {
	// Standard check value for CRC-16/XMODEM.
	if got := crc16CCITT([]byte("123456789")); got != 0x31c3 {
		t.Fatalf("crc16CCITT(\"123456789\") = %#04x, want 0x31c3", got)
	}
}

func TestXmodemSend(t *testing.T) {
	image := make([]byte, 300)
	for i := range image {
		image[i] = byte(i)
	}
	fake := &fakeBootloader{seq: 1, uploadStarted: true}
	var progress []int
	err := xmodemSend(context.Background(), fake, image, func(done, total int) error {
		progress = append(progress, done)
		return nil
	})
	if err != nil {
		t.Fatalf("xmodemSend() error = %v", err)
	}
	if fake.eots != 1 {
		t.Fatalf("EOT count = %d, want 1", fake.eots)
	}
	if fake.blockWrites != 3 {
		t.Fatalf("block writes = %d, want 3", fake.blockWrites)
	}
	want := append(append([]byte{}, image...), bytes.Repeat([]byte{xmodemPad}, 3*xmodemBlockSize-len(image))...)
	if !bytes.Equal(fake.image, want) {
		t.Fatalf("received image mismatch: got %d bytes, want %d", len(fake.image), len(want))
	}
	if len(progress) != 3 {
		t.Fatalf("progress calls = %d, want 3", len(progress))
	}
}

func TestXmodemSendRetries(t *testing.T) {
	image := make([]byte, 128)
	fake := &fakeBootloader{seq: 1, uploadStarted: true, nakOnce: true}
	err := xmodemSend(context.Background(), fake, image, func(done, total int) error { return nil })
	if err != nil {
		t.Fatalf("xmodemSend() error = %v", err)
	}
	if fake.blockWrites != 2 {
		t.Fatalf("block writes = %d, want 2 (one retry)", fake.blockWrites)
	}
	if !bytes.Equal(fake.image, image) {
		t.Fatal("received image mismatch after retry")
	}
}

func TestXmodemSendCancel(t *testing.T) {
	image := make([]byte, 128)
	fake := &fakeBootloader{seq: 1, uploadStarted: true, canOnce: true}
	err := xmodemSend(context.Background(), fake, image, func(done, total int) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("xmodemSend() error = %v, want cancellation", err)
	}
}

func TestBootloaderActive(t *testing.T) {
	shortenBootloaderTimings(t)
	if !bootloaderActive(&fakeBootloader{entered: true}) {
		t.Fatal("bootloaderActive() = false for a serving bootloader")
	}
	if bootloaderActive(&fakeBootloader{}) {
		t.Fatal("bootloaderActive() = true without the menu")
	}
}

func TestEnterBootloader(t *testing.T) {
	shortenBootloaderTimings(t)
	fake := &fakeBootloader{}
	if err := enterBootloader(context.Background(), fake, io.Discard); err != nil {
		t.Fatalf("enterBootloader() error = %v", err)
	}
	if fake.breaks != 1 {
		t.Fatalf("break cycles = %d, want 1", fake.breaks)
	}
	if !fake.dtr {
		t.Fatal("DTR not asserted")
	}
	if fake.rts {
		t.Fatal("RTS not de-asserted")
	}
}

func TestBootloaderConversation(t *testing.T) {
	shortenBootloaderTimings(t)
	fake := &fakeBootloader{entered: true, seq: 1}
	if !bootloaderActive(fake) {
		t.Fatal("bootloader not active")
	}
	image := make([]byte, 200)
	for i := range image {
		image[i] = byte(255 - i)
	}
	if err := startUpload(context.Background(), fake); err != nil {
		t.Fatalf("startUpload() error = %v", err)
	}
	err := xmodemSend(context.Background(), fake, image, func(done, total int) error { return nil })
	if err != nil {
		t.Fatalf("xmodemSend() error = %v", err)
	}
	var warned bytes.Buffer
	if err := runFirmware(context.Background(), fake, &warned); err != nil {
		t.Fatalf("runFirmware() error = %v", err)
	}
	if !fake.ran {
		t.Fatal("run command not received")
	}
	if warned.Len() > 0 {
		t.Fatalf("runFirmware() warned %q, want none", warned.String())
	}
	want := append(append([]byte{}, image...), bytes.Repeat([]byte{xmodemPad}, 2*xmodemBlockSize-len(image))...)
	if !bytes.Equal(fake.image, want) {
		t.Fatalf("received image mismatch: got %d bytes, want %d", len(fake.image), len(want))
	}
}
