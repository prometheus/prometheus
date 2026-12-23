// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package treecache

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-zookeeper/zk"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// startFakeZKServer starts an in-process ZooKeeper wire-protocol test server
// serving static znode data. If blockGetData is non-nil, GetData requests wait
// until the channel closes or the client disconnects.
func startFakeZKServer(t *testing.T, nodes map[string][]byte, blockGetData <-chan struct{}, onGetData func(path string)) string {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var (
		wg      sync.WaitGroup
		connsMu sync.Mutex
		conns   = make(map[net.Conn]struct{})
	)
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	})

	const (
		opGetData      = 4
		opPing         = 11
		opGetChildren2 = 12
		opClose        = -11
		errNoNode      = -101
		statSize       = 68
	)

	childrenOf := func(dir string) []string {
		prefix := dir
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		var out []string
		for p := range nodes {
			if p == dir || !strings.HasPrefix(p, prefix) {
				continue
			}
			rest := strings.TrimPrefix(p, prefix)
			if !strings.Contains(rest, "/") {
				out = append(out, rest)
			}
		}
		return out
	}

	writeFrame := func(conn net.Conn, payload []byte) error {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
		if _, err := conn.Write(hdr[:]); err != nil {
			return err
		}
		_, err := conn.Write(payload)
		return err
	}

	readFrame := func(conn net.Conn) ([]byte, error) {
		var hdr [4]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return nil, err
		}
		buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
		if _, err := io.ReadFull(conn, buf); err != nil {
			return nil, err
		}
		return buf, nil
	}

	handleConn := func(conn net.Conn) {
		defer conn.Close()

		// Read connectRequest and reply with connectResponse.
		if _, err := readFrame(conn); err != nil {
			return
		}
		connResp := make([]byte, 36)
		binary.BigEndian.PutUint32(connResp[4:8], 5000) // Timeout ms.
		binary.BigEndian.PutUint64(connResp[8:16], 1)   // SessionID.
		binary.BigEndian.PutUint32(connResp[16:20], 16) // Passwd length (16 zero bytes follow).
		if err := writeFrame(conn, connResp); err != nil {
			return
		}

		for {
			req, err := readFrame(conn)
			if err != nil || len(req) < 8 {
				return
			}
			xid := int32(binary.BigEndian.Uint32(req[0:4]))
			opcode := int32(binary.BigEndian.Uint32(req[4:8]))

			replyHeader := func(errCode int32) []byte {
				b := make([]byte, 16)
				binary.BigEndian.PutUint32(b[0:4], uint32(xid))
				binary.BigEndian.PutUint64(b[4:12], 1)
				binary.BigEndian.PutUint32(b[12:16], uint32(errCode))
				return b
			}

			switch opcode {
			case opPing:
				if err := writeFrame(conn, replyHeader(0)); err != nil {
					return
				}
			case opClose:
				_ = writeFrame(conn, replyHeader(0))
				return
			case opGetData:
				if len(req) < 12 {
					return
				}
				pLen := binary.BigEndian.Uint32(req[8:12])
				path := string(req[12 : 12+pLen])
				if onGetData != nil {
					onGetData(path)
				}
				if blockGetData != nil {
					<-blockGetData
					return
				}
				data, ok := nodes[path]
				if !ok {
					if err := writeFrame(conn, replyHeader(errNoNode)); err != nil {
						return
					}
					continue
				}
				resp := replyHeader(0)
				resp = binary.BigEndian.AppendUint32(resp, uint32(len(data)))
				resp = append(resp, data...)
				resp = append(resp, make([]byte, statSize)...)
				if err := writeFrame(conn, resp); err != nil {
					return
				}
			case opGetChildren2:
				if len(req) < 12 {
					return
				}
				pLen := binary.BigEndian.Uint32(req[8:12])
				path := string(req[12 : 12+pLen])
				children := childrenOf(path)
				resp := replyHeader(0)
				resp = binary.BigEndian.AppendUint32(resp, uint32(len(children)))
				for _, c := range children {
					resp = binary.BigEndian.AppendUint32(resp, uint32(len(c)))
					resp = append(resp, c...)
				}
				resp = append(resp, make([]byte, statSize)...)
				if err := writeFrame(conn, resp); err != nil {
					return
				}
			default:
				return
			}
		}
	}

	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns[conn] = struct{}{}
			connsMu.Unlock()
			wg.Go(func() {
				defer func() {
					connsMu.Lock()
					delete(conns, conn)
					connsMu.Unlock()
				}()
				handleConn(conn)
			})
		}
	})

	return ln.Addr().String()
}

func TestZookeeperTreeCacheStopWhileBlockedSendingEvent(t *testing.T) {
	nodes := map[string][]byte{
		"/services":   []byte("root"),
		"/services/a": []byte("a"),
		"/services/b": []byte("b"),
	}
	getDataSeen := make(chan string, 8)
	addr := startFakeZKServer(t, nodes, nil, func(path string) {
		select {
		case getDataSeen <- path:
		default:
		}
	})

	logger := promslog.NewNopLogger()
	conn, _, err := zk.Connect([]string{addr}, 5*time.Second, func(c *zk.Conn) {
		c.SetLogger(NewZookeeperLogger(logger))
	})
	require.NoError(t, err)
	defer conn.Close()

	events := make(chan ZookeeperTreeCacheEvent)
	tc := NewZookeeperTreeCache(conn, "/services", events, logger)

	// Wait until treecache has fetched /services and is blocked sending on unread events.
	select {
	case <-getDataSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial GetW")
	}
	// Give loop a moment to block on tc.events <- ... (unbuffered, nobody reading).
	time.Sleep(50 * time.Millisecond)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tc.Stop()
		// Calling Stop twice must also be safe.
		tc.Stop()
		for range events {
		}
	}()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("ZookeeperTreeCache.Stop deadlocked while blocked sending on events")
	}
}
