/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package chartpr

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"golang.org/x/net/proxy"
)

// deadlineScheme names a dialer that is not a real proxy. go-git gives no access
// to its SSH connection, and a proxy dialer is the only place to set a deadline.
const deadlineScheme = "smooth-deadline"

func init() {
	proxy.RegisterDialerType(deadlineScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		nanos, err := strconv.ParseInt(u.Host, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid connection deadline: %w", err)
		}
		return deadlineDialer{time.Unix(0, nanos)}, nil
	})
}

// proxyOptions makes go-git close its SSH connection when ctx expires.
func proxyOptions(ctx context.Context) transport.ProxyOptions {
	deadline, ok := ctx.Deadline()
	if !ok {
		return transport.ProxyOptions{}
	}
	return transport.ProxyOptions{URL: fmt.Sprintf("%s://%d", deadlineScheme, deadline.UnixNano())}
}

type deadlineDialer struct{ deadline time.Time }

func (d deadlineDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d deadlineDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithDeadline(ctx, d.deadline)
	defer cancel()
	conn, err := proxy.Dial(ctx, network, addr) // still honors ALL_PROXY
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(d.deadline); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
