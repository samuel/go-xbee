package xbee

import (
	"io"

	"samuelks.com/serial"
)

func OpenPort(dev string, baud int) (io.ReadWriteCloser, error) {
	return serial.Open(dev, serial.Mode{BaudRate: baud, DataBits: 8})
}
