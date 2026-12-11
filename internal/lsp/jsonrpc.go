package lsp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"sync"
	"sync/atomic"
)

type message struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("jsonrpc %d: %s", e.Code, e.Message) }

const (
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
	codeCancelled      = -32800
)

// conn is a JSON-RPC 2.0 connection with LSP base-protocol framing.
type conn struct {
	r *bufio.Reader
	w io.Writer

	// Outgoing messages are queued and written by one goroutine, so the read loop
	// never blocks on a client that is busy writing to us.
	wmu     sync.Mutex
	wcond   *sync.Cond
	queue   [][]byte
	werr    error
	nextID  atomic.Int64
	pmu     sync.Mutex
	pending map[string]chan *message
}

func newConn(r io.Reader, w io.Writer) *conn {
	c := &conn{r: bufio.NewReader(r), w: w, pending: map[string]chan *message{}}
	c.wcond = sync.NewCond(&c.wmu)
	go c.writeLoop()
	return c
}

func (c *conn) writeLoop() {
	for {
		c.wmu.Lock()
		for len(c.queue) == 0 && c.werr == nil {
			c.wcond.Wait()
		}
		if c.werr != nil {
			c.wmu.Unlock()
			return
		}
		b := c.queue[0]
		c.queue = c.queue[1:]
		c.wmu.Unlock()
		if _, err := c.w.Write(b); err != nil {
			c.wmu.Lock()
			c.werr = err
			c.wmu.Unlock()
		}
	}
}

// stop ends the writer goroutine.
func (c *conn) stop() {
	c.wmu.Lock()
	if c.werr == nil {
		c.werr = io.ErrClosedPipe
	}
	c.wmu.Unlock()
	c.wcond.Broadcast()
}

func (c *conn) read() (*message, error) {
	h, err := textproto.NewReader(c.r).ReadMIMEHeader()
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(h.Get("Content-Length"))
	if err != nil {
		return nil, fmt.Errorf("bad Content-Length: %w", err)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.r, buf); err != nil {
		return nil, err
	}
	var m message
	if err := json.Unmarshal(buf, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (c *conn) write(m *message) error {
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	frame := append([]byte(fmt.Sprintf("Content-Length: %d\r\n\r\n", len(b))), b...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.werr != nil {
		return c.werr
	}
	c.queue = append(c.queue, frame)
	c.wcond.Signal()
	return nil
}

func (c *conn) reply(id *json.RawMessage, result any, err error) error {
	m := &message{ID: id}
	if err != nil {
		e, ok := err.(*rpcError)
		if !ok {
			e = &rpcError{Code: codeInternal, Message: err.Error()}
		}
		m.Error = e
	} else {
		b, merr := json.Marshal(result)
		if merr != nil {
			return merr
		}
		m.Result = b
	}
	return c.write(m)
}

func (c *conn) notify(method string, params any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(&message{Method: method, Params: b})
}

// call sends a request to the client and waits for its response. result may be nil.
func (c *conn) call(method string, params any, result any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	id := json.RawMessage(strconv.FormatInt(c.nextID.Add(1), 10))
	ch := make(chan *message, 1)
	c.pmu.Lock()
	c.pending[string(id)] = ch
	c.pmu.Unlock()
	if err := c.write(&message{ID: &id, Method: method, Params: b}); err != nil {
		return err
	}
	resp := <-ch
	if resp == nil {
		return io.ErrClosedPipe
	}
	if resp.Error != nil {
		return resp.Error
	}
	if result != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, result)
	}
	return nil
}

// deliver routes a response from the client to the waiting call. It reports whether m was a response.
func (c *conn) deliver(m *message) bool {
	if m.Method != "" || m.ID == nil {
		return false
	}
	c.pmu.Lock()
	ch, ok := c.pending[string(*m.ID)]
	delete(c.pending, string(*m.ID))
	c.pmu.Unlock()
	if ok {
		ch <- m
	}
	return true
}

func (c *conn) closePending() {
	c.stop()
	c.pmu.Lock()
	defer c.pmu.Unlock()
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
}
