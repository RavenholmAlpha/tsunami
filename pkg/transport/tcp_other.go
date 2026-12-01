//go:build !linux && !darwin

package transport

import "net"

func applyTCPBuffers(conn *net.TCPConn, cfg *TCPConfig) error {
	if cfg.SendBufferSize > 0 {
		if err := conn.SetWriteBuffer(cfg.SendBufferSize); err != nil {
			return err
		}
	}
	if cfg.RecvBufferSize > 0 {
		if err := conn.SetReadBuffer(cfg.RecvBufferSize); err != nil {
			return err
		}
	}
	return nil
}
