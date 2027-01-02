package telemetry

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
)

type Policy struct {
	Prometheus   string `json:"prometheus,omitempty"`
	OTLP         string `json:"otlp,omitempty"`
	TracePercent int    `json:"trace_percent,omitempty"`
}

func (p Policy) Validate() error {
	if p.Prometheus != "" {
		addr, err := netip.ParseAddrPort(p.Prometheus)
		if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
			return errors.New("Prometheus requires a numeric loopback socket")
		}
	}
	if p.OTLP != "" {
		u, err := url.Parse(p.OTLP)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" ||
			u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
			return errors.New("OTLP requires an HTTPS or numeric loopback HTTP origin")
		}
	}
	if p.TracePercent < 0 || p.TracePercent > 100 || p.OTLP == "" && p.TracePercent > 0 {
		return errors.New("trace_percent requires OTLP and a value in 0-100")
	}
	return nil
}
