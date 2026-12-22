package app

import (
	"context"

	"github.com/ifZenElse-team/watari/internal/awg"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

// awgBackend provides AmneziaWG tunnels to the pool.
type awgBackend struct{}

func (awgBackend) Inspect(data []byte) (upstream.KeyInfo, error) {
	c, err := awg.Parse(data)
	if err != nil {
		return upstream.KeyInfo{}, err
	}
	return upstream.KeyInfo{Endpoint: c.Peers[0].Endpoint, Peers: len(c.Peers)}, nil
}

func (awgBackend) Start(ctx context.Context, data []byte, opt upstream.StartOptions) (upstream.Tunnel, error) {
	cfg, err := awg.Parse(data)
	if err != nil {
		return nil, err
	}
	t, err := awg.Start(ctx, cfg, awg.Options{DNS: opt.DNS, MTU: opt.MTU, Logger: opt.Logger, Endpoint: opt.Endpoint})
	if err != nil {
		return nil, err
	}
	return awgTunnel{t}, nil
}

// Check validates a new key file on a device without bringing it up (before
// the running tunnel is stopped).
func (awgBackend) Check(_ context.Context, data []byte, opt upstream.StartOptions) error {
	cfg, err := awg.Parse(data)
	if err != nil {
		return err
	}
	return awg.Check(cfg, awg.Options{DNS: opt.DNS, MTU: opt.MTU})
}

type awgTunnel struct{ *awg.Tunnel }

func (t awgTunnel) Stats() upstream.TunnelStats {
	s := t.Tunnel.Stats()
	return upstream.TunnelStats{LastHandshake: s.LastHandshake, RxBytes: s.RxBytes, TxBytes: s.TxBytes, SendErrors: s.SendErrors}
}
