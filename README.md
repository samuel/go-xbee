# Go package to communicate with XBee devices.

## Device lifecycle

Pass an `io.ReadWriteCloser` to `xbee.Open`. The `XBee` instance takes ownership
of the device; call `Close` to close it and stop the reader. `EventChan` is
receive-only and closes after the reader exits.
