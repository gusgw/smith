package rootd

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Pin keeps an agent's model to particular hosts behind a router, such as
// OpenRouter or Vercel's AI Gateway, which otherwise choose among every host
// that serves the model. The agent's record keeps what the owner asked for;
// the root service writes the service's own form into OpenCode's settings
// at every start, which OpenCode adds to each request's body (issue #197).
type Pin struct {
	Service   string   `json:"service"`
	Hosts     []string `json:"hosts"`
	Precision string   `json:"precision,omitempty"`
}

// The services a pin may be for. Vercel's is alpha: it is tested only by
// the shape of the request, never against Vercel itself (Angus, 22 December
// 2026).
const (
	OpenRouter = "openrouter"
	Vercel     = "vercel"
)

var (
	// pinHost is a host's name as the service writes it, such as coreweave;
	// OpenRouter also names a host's particular offer, such as
	// deepinfra/turbo.
	pinHost      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}(/[a-z0-9][a-z0-9-]{0,63})?$`)
	pinPrecision = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
)

// maxPinHosts is the most hosts a pin may name.
const maxPinHosts = 8

// newPin checks a pin's words: the service, the hosts separated by commas
// in the order to try them, and a precision, which only OpenRouter can
// choose.
func newPin(service, hosts, precision string) (*Pin, error) {
	if service != OpenRouter && service != Vercel {
		return nil, fmt.Errorf("%q is not a service a pin can be for: %s or %s", service, OpenRouter, Vercel)
	}
	p := &Pin{Service: service, Precision: precision}
	for _, h := range strings.Split(hosts, ",") {
		switch {
		case !pinHost.MatchString(h):
			return nil, fmt.Errorf("%q is not a host's name, such as coreweave", h)
		case strings.Contains(h, "/") && service != OpenRouter:
			return nil, fmt.Errorf("%q names an offer of a host, which only OpenRouter can choose", h)
		case slices.Contains(p.Hosts, h):
			return nil, fmt.Errorf("%q is named twice", h)
		}
		p.Hosts = append(p.Hosts, h)
	}
	switch {
	case len(p.Hosts) > maxPinHosts:
		return nil, fmt.Errorf("a pin names at most %d hosts", maxPinHosts)
	case precision != "" && service != OpenRouter:
		return nil, fmt.Errorf("a precision cannot be chosen through Vercel's gateway; leave it out")
	case precision != "" && !pinPrecision.MatchString(precision):
		return nil, fmt.Errorf("%q is not a precision, such as int4 or fp8", precision)
	}
	return p, nil
}

// String says what the pin keeps the model to, such as "coreweave at int4,
// through OpenRouter".
func (p Pin) String() string {
	s := strings.Join(p.Hosts, ", then ")
	if p.Precision != "" {
		s += " at " + p.Precision
	}
	return s + ", through " + map[string]string{OpenRouter: "OpenRouter", Vercel: "Vercel"}[p.Service]
}

// Body is the pin in its service's own form, for every request's body. No
// other host may answer, even when these are busy.
func (p Pin) Body() map[string]any {
	if p.Service == Vercel {
		return map[string]any{"providerOptions": map[string]any{"gateway": map[string]any{
			"only": p.Hosts, "order": p.Hosts}}}
	}
	provider := map[string]any{"only": p.Hosts, "order": p.Hosts, "allow_fallbacks": false}
	if p.Precision != "" {
		provider["quantizations"] = []string{p.Precision}
	}
	return map[string]any{"provider": provider}
}
