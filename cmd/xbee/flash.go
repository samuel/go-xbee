package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"samuelks.com/serial"
	"samuelks.com/xbee"
)

const (
	// bootloaderBaud is the fixed rate of the XBee bootloader menu.
	bootloaderBaud = 115200
	// bootloaderPrompt is the menu prompt that the Ember (S2/S2B/S2C) and
	// Gecko (XBee 3 and later) bootloaders print when active.
	bootloaderPrompt = "BL >"
	// bootloaderTestChar reprints the bootloader menu.
	bootloaderTestChar = "\n"
	// bootloaderInvokeRetain preserves configuration when passed to the %P
	// command on pre-Gecko hardware.
	bootloaderInvokeRetain = 0x5441
	// geckoHardware is the first hardware version generation (XBee 3) whose
	// %P command takes no argument.
	geckoHardware = 0x4000

	xmodemSOH       = 0x01
	xmodemEOT       = 0x04
	xmodemACK       = 0x06
	xmodemNAK       = 0x15
	xmodemCAN       = 0x18
	xmodemReady     = 'C'
	xmodemBlockSize = 128
	xmodemRetries   = 10
	// xmodemPad fills the final block; the XBee bootloaders expect 0xff.
	xmodemPad = 0xff

	xmodemStartTimeout   = 3 * time.Second
	xmodemFirstBlockWait = 5 * time.Second
	xmodemBlockWait      = 1 * time.Second
)

// Bootloader entry timing. Variables so tests can shorten them.
var (
	// breakResetDuration exceeds the five seconds of break that reset a
	// module, so that it reboots with the break asserted and the pin states
	// the bootloader requires (DTR/SLEEP_RQ low, RTS high).
	breakResetDuration     = 10 * time.Second
	bootloaderEntryTimeout = 60 * time.Second
	bootloaderProbeTimeout = 500 * time.Millisecond
	bootloaderSettleWait   = time.Second
)

// bootloaderPort is the subset of *serial.Port used to talk to the
// bootloader.
type bootloaderPort interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	ResetInput() error
	SetBreak(bool) error
	SetDTR(bool) error
	SetRTS(bool) error
}

// runFlash writes a firmware image to the XBee on device, or the discovered
// one, through the serial bootloader.
func runFlash(ctx context.Context, device string, baud int, imageFile string, out, errOut io.Writer) (flashErr error) {
	image, err := os.ReadFile(imageFile)
	if err != nil {
		return fmt.Errorf("read firmware image: %w", err)
	}
	if len(image) == 0 {
		return fmt.Errorf("firmware image %s is empty", imageFile)
	}
	switch ext := strings.ToLower(filepath.Ext(imageFile)); ext {
	case ".ebl", ".gbl", ".bin":
	default:
		if _, err := fmt.Fprintf(errOut, "Warning: image extension %q is not a usual XBee image (.ebl or .gbl)\n", ext); err != nil {
			return err
		}
	}

	var radio *xbee.XBee
	var path string
	if device == "" {
		discovered, port, err := discoverRadio(ctx, baud)
		if err != nil {
			return err
		}
		radio, path = discovered, port.Path
		if _, err := fmt.Fprintf(errOut, "Discovered XBee on %s\n", portLabel(port)); err != nil {
			return err
		}
	} else {
		var openErr error
		radio, openErr = openRadio(device, baud)
		if openErr != nil {
			return openErr
		}
		path = device
	}

	// If the application still answers, have it reboot into the bootloader
	// with %P. That is quicker than the break reset and, with the argument
	// below, keeps the configuration on pre-Gecko hardware.
	atCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	hw, hwErr := radio.HardwareVersion(atCtx)
	if hwErr == nil {
		arg := []byte{byte(bootloaderInvokeRetain >> 8), byte(bootloaderInvokeRetain & 0xff)}
		if hw >= geckoHardware {
			arg = nil
		}
		// A failed %P only means the break reset below is used instead.
		_, _ = radio.AT(atCtx, xbee.ATCommand{'%', 'P'}, arg)
		_ = sleepCtx(atCtx, bootloaderSettleWait)
	}
	cancel()
	if err := radio.Close(); err != nil {
		return fmt.Errorf("close XBee device: %w", err)
	}

	port, err := serial.Open(path, serial.Mode{BaudRate: bootloaderBaud, DataBits: 8})
	if err != nil {
		return fmt.Errorf("open serial device: %w", err)
	}
	defer func() {
		if closeErr := port.Close(); closeErr != nil {
			flashErr = errors.Join(flashErr, fmt.Errorf("close serial device: %w", closeErr))
		}
	}()

	if !bootloaderActive(port) {
		if err := enterBootloader(ctx, port, errOut); err != nil {
			return err
		}
	}
	blocks := (len(image) + xmodemBlockSize - 1) / xmodemBlockSize
	if _, err := fmt.Fprintf(errOut, "Sending %s: %d bytes in %d blocks\n", filepath.Base(imageFile), len(image), blocks); err != nil {
		return err
	}
	if err := startUpload(ctx, port); err != nil {
		return err
	}
	lastStep := -1
	err = xmodemSend(ctx, port, image, func(done, total int) error {
		step := done * 10 / total
		if step == lastStep || step <= 0 {
			return nil
		}
		lastStep = step
		_, err := fmt.Fprintf(errOut, "Transfer: %d%% (%d/%d blocks)\n", done*100/total, done, total)
		return err
	})
	if err != nil {
		return fmt.Errorf("transfer image: %w", err)
	}
	if err := runFirmware(ctx, port, errOut); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "Firmware update complete."); err != nil {
		return err
	}
	return nil
}

// bootloaderActive reports whether the bootloader menu answers on port.
func bootloaderActive(port bootloaderPort) bool {
	for range 3 {
		// Stale input would only confuse the prompt scan.
		if err := port.ResetInput(); err != nil {
			return false
		}
		if _, err := port.Write([]byte(bootloaderTestChar)); err != nil {
			return false
		}
		resp, err := readFor(port, bootloaderProbeTimeout)
		if err == nil && bytes.Contains(resp, []byte(bootloaderPrompt)) {
			return true
		}
	}
	return false
}

// enterBootloader resets the module into the bootloader by holding a serial
// break with DTR asserted and RTS de-asserted, the pin state the bootloader
// requires at power-up. A break held over five seconds resets the module by
// itself; a power cycle or reset while the break is held works as well.
func enterBootloader(ctx context.Context, port bootloaderPort, errOut io.Writer) error {
	if _, err := fmt.Fprintln(errOut, "Resetting module into the bootloader; power-cycle it or press RESET now if it does not reset on its own."); err != nil {
		return err
	}
	deadline := time.Now().Add(bootloaderEntryTimeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := port.SetRTS(false); err != nil {
			return fmt.Errorf("de-assert RTS: %w", err)
		}
		if err := port.SetDTR(true); err != nil {
			return fmt.Errorf("assert DTR: %w", err)
		}
		if err := port.SetBreak(true); err != nil {
			return fmt.Errorf("assert break: %w", err)
		}
		sleepErr := sleepCtx(ctx, breakResetDuration)
		if err := port.SetBreak(false); err != nil {
			return fmt.Errorf("release break: %w", err)
		}
		if sleepErr != nil {
			return sleepErr
		}
		if bootloaderActive(port) {
			return nil
		}
	}
	return errors.New("module did not enter the bootloader; check the DTR, RTS, and DIN wiring, then try again")
}

// startUpload selects bootloader menu option 1 and waits for the XMODEM ready
// character.
func startUpload(ctx context.Context, port bootloaderPort) error {
	if _, err := port.Write([]byte(bootloaderTestChar)); err != nil {
		return err
	}
	if err := sleepCtx(ctx, bootloaderSettleWait); err != nil {
		return err
	}
	// Discard the echoed menu so it cannot be mistaken for XMODEM traffic.
	if err := port.ResetInput(); err != nil {
		return err
	}
	if _, err := port.Write([]byte("1")); err != nil {
		return err
	}
	if err := sleepCtx(ctx, bootloaderSettleWait/2); err != nil {
		return err
	}
	if err := port.ResetInput(); err != nil {
		return err
	}
	return waitReady(port, xmodemStartTimeout)
}

// xmodemSend streams image to the bootloader with XMODEM-CRC.
func xmodemSend(ctx context.Context, port bootloaderPort, image []byte, progress func(done, total int) error) error {
	// The bootloader keeps polling 'C' until the first block arrives.
	if err := waitReady(port, xmodemStartTimeout); err != nil {
		return err
	}
	blocks := (len(image) + xmodemBlockSize - 1) / xmodemBlockSize
	seq := byte(1)
	for i := range blocks {
		if err := ctx.Err(); err != nil {
			return err
		}
		var block [xmodemBlockSize]byte
		end := min((i+1)*xmodemBlockSize, len(image))
		chunk := image[i*xmodemBlockSize : end]
		copy(block[:], chunk)
		for j := len(chunk); j < len(block); j++ {
			block[j] = xmodemPad
		}
		frame := make([]byte, 3+xmodemBlockSize+2)
		frame[0] = xmodemSOH
		frame[1] = seq
		frame[2] = ^seq
		copy(frame[3:], block[:])
		crc := crc16CCITT(block[:])
		frame[3+xmodemBlockSize] = byte(crc >> 8)
		frame[4+xmodemBlockSize] = byte(crc)
		if err := sendBlock(ctx, port, frame, i == 0); err != nil {
			return fmt.Errorf("block %d: %w", i+1, err)
		}
		seq++
		if err := progress(i+1, blocks); err != nil {
			return err
		}
	}
	return sendEOT(ctx, port)
}

// sendBlock writes one XMODEM block and waits for the bootloader's answer.
func sendBlock(ctx context.Context, port bootloaderPort, frame []byte, first bool) error {
	wait := xmodemBlockWait
	if first {
		// Some modules take several seconds to answer the first block.
		wait = xmodemFirstBlockWait
	}
	for range xmodemRetries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := port.Write(frame); err != nil {
			return err
		}
		b, err := readByte(port, wait)
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		switch b {
		case xmodemACK:
			return nil
		case xmodemCAN:
			return errors.New("bootloader cancelled the transfer; power-cycle the module and try again")
		}
		// A NAK, a stale 'C', or silence: resend the block.
	}
	return errors.New("bootloader did not acknowledge the block")
}

func sendEOT(ctx context.Context, port bootloaderPort) error {
	for range xmodemRetries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := port.Write([]byte{xmodemEOT}); err != nil {
			return err
		}
		b, err := readByte(port, xmodemBlockWait)
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		switch b {
		case xmodemACK:
			return nil
		case xmodemCAN:
			return errors.New("bootloader cancelled the transfer; power-cycle the module and try again")
		}
		// A NAK on the first EOT is normal; send it again.
	}
	return errors.New("bootloader did not acknowledge the end of the transfer")
}

// readByte reads a single byte, reporting os.ErrDeadlineExceeded when
// nothing arrives before the deadline.
func readByte(port bootloaderPort, wait time.Duration) (byte, error) {
	if err := port.SetReadDeadline(time.Now().Add(wait)); err != nil {
		return 0, err
	}
	defer func() {
		// See readFor: clearing the deadline is best effort.
		_ = port.SetReadDeadline(time.Time{})
	}()
	var buf [1]byte
	n, err := port.Read(buf[:])
	if n > 0 {
		return buf[0], nil
	}
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		return 0, os.ErrDeadlineExceeded
	}
	return 0, err
}

// waitReady waits for the bootloader's XMODEM ready character.
func waitReady(port bootloaderPort, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := readByte(port, time.Until(deadline))
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			return err
		}
		if b == xmodemReady {
			return nil
		}
	}
	return errors.New("bootloader did not request the image")
}

// runFirmware selects bootloader menu option 2 to start the new image.
func runFirmware(ctx context.Context, port bootloaderPort, errOut io.Writer) error {
	if _, err := port.Write([]byte(bootloaderTestChar)); err != nil {
		return err
	}
	if err := sleepCtx(ctx, bootloaderSettleWait); err != nil {
		return err
	}
	if err := port.ResetInput(); err != nil {
		return err
	}
	if _, err := port.Write([]byte("2")); err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b, err := readByte(port, time.Until(deadline))
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			}
			return err
		}
		if b == '2' {
			return nil
		}
	}
	if _, err := fmt.Fprintln(errOut, "Bootloader did not confirm the run command; power-cycle the module if it does not restart."); err != nil {
		return err
	}
	return nil
}

// readFor reads whatever arrives on port before the deadline.
func readFor(port bootloaderPort, d time.Duration) ([]byte, error) {
	if err := port.SetReadDeadline(time.Now().Add(d)); err != nil {
		return nil, err
	}
	defer func() {
		// The port is reused after this call; a failure to clear the
		// deadline leaves it in the past, which reads treat as a timeout.
		_ = port.SetReadDeadline(time.Time{})
	}()
	var buf bytes.Buffer
	var tmp [256]byte
	for {
		n, err := port.Read(tmp[:])
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return buf.Bytes(), nil
			}
			return buf.Bytes(), err
		}
	}
}

// crc16CCITT is the XMODEM CRC: polynomial 0x1021, initial value 0.
func crc16CCITT(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
