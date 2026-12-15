package depwatch

import (
	"net/http"
	"time"
)

// Classify names the dependency a request belongs to and may refine the
// outcome of its response. An empty dependency leaves the request uncounted.
type Classify func(req *http.Request, resp *http.Response) (dep string, ok bool, code string)

type transport struct {
	base     http.RoundTripper
	classify Classify
}

// Transport wraps base so every round trip is recorded on the default
// watcher under the dependency classify returns. A nil base is
// http.DefaultTransport as it stands at request time.
func Transport(base http.RoundTripper, classify Classify) http.RoundTripper {
	return &transport{base: base, classify: classify}
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if Default() == nil {
		return base.RoundTrip(req)
	}
	start := time.Now()
	resp, err := base.RoundTrip(req)
	if err != nil {
		if code, counted := ErrCode(err); counted {
			if dep, _, _ := t.classify(req, nil); dep != "" {
				Record(dep, req.Method, false, code, time.Since(start))
			}
		}
		return resp, err
	}
	if dep, ok, code := t.classify(req, resp); dep != "" {
		Record(dep, req.Method, ok, code, time.Since(start))
	}
	return resp, err
}
