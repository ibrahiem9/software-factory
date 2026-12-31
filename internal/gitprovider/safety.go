package gitprovider

import (
	"github.com/ibrahiem9/software-factory-public/internal/safetycontext"
	"net/http"
)

type safetyTransport struct{ next http.RoundTripper }

func (t safetyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := safetycontext.Check(r.Context()); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(r)
}

// Copying the client retains its timeout and redirect policy without mutating a
// shared client. The transport checks every call, including redirected requests.
func safeDo(client *http.Client, r *http.Request) (*http.Response, error) {
	copy := *client
	transport := copy.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copy.Transport = safetyTransport{transport}
	return copy.Do(r)
}
