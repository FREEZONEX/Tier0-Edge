package sourceprotocol

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Minimal KNXnet/IP UDP tunnelling client. The wire format below was verified
// against knxd 0.14 with packet captures; it deliberately avoids the knx-go
// cemi layer, whose APCI packing merges the first payload octet into the
// service identifier and truncates values to six bits in both directions.
//
// Frame layout as observed on the knxd wire:
//
//	header    06 10 <service:2> <total length:2>
//	CONNECT_REQUEST (0x0205)
//	  body = HPAI control (8) + HPAI data (8) + CRI (04 04 02 00)
//	CONNECT_RESPONSE (0x0206), knxd packs channel first:
//	  body = channel (1) + status (1) + HPAI (8) + CRD (04 04 <individual addr:2>)
//	  the specification order (HPAI + CRD + channel + status) is also accepted
//	CONNECTIONSTATE_REQUEST (0x0207)
//	  body = channel (1) + reserved (1) + HPAI (8)
//	CONNECTIONSTATE_RESPONSE (0x0208) body = channel (1) + status (1)
//	DISCONNECT_REQUEST (0x0209) body = channel (1) + status (1) + HPAI (8)
//	DISCONNECT_RESPONSE (0x020A) body = channel (1) + status (1)
//	TUNNELLING_REQUEST (0x0420), no HPAI on the knxd wire:
//	  body = 04 <channel> <sequence> 00 + cEMI frame
//	TUNNELLING_ACK (0x0421)
//	  body = 04 <channel> <sequence> <status>
//
// The cEMI L_Data frame is message code, additional info length, control
// octets, source, destination, NPDU length and the TPDU. The group TPDU
// carries the APCI in the second octet's high bits and the payload from the
// third octet on, so a DPT9 write of 21.0 travels as TPDU 00 80 0C 1A.
const (
	knxServiceConnectRequest          = 0x0205
	knxServiceConnectResponse         = 0x0206
	knxServiceConnectionStateRequest  = 0x0207
	knxServiceConnectionStateResponse = 0x0208
	knxServiceDisconnectRequest       = 0x0209
	knxServiceDisconnectResponse      = 0x020A
	knxServiceTunnellingRequest       = 0x0420
	knxServiceTunnellingAck           = 0x0421
)

// cEMI L_Data message codes seen on the knxd tunnel: requests sent by other
// tunnel peers arrive as 0x11, bus-to-tunnel traffic as 0x29 and the echo of
// the sender's own frame as 0x2E. Standard gateways may use 0x2E for inbound
// indications as well, so all three are accepted.
const (
	knxCemiLDataReq = 0x11
	knxCemiLDataCon = 0x29
	knxCemiLDataInd = 0x2E
)

// Group service identifiers carried in the TPDU's second octet.
const (
	knxAPCIGroupRead     = 0
	knxAPCIGroupResponse = 1
	knxAPCIGroupWrite    = 2
)

const (
	knxHeartbeatInterval  = 30 * time.Second
	knxAckTimeout         = 2 * time.Second
	knxHandshakeTimeout   = 5 * time.Second
	knxControlChannelSize = 8
)

// errKNXNotSent marks failures where the frame never left this host, so a
// caller may retry safely. Once the frame reached the socket its fate is
// unknown and must not be replayed automatically.
var errKNXNotSent = errors.New("knx: frame not sent")

// knxGroupEvent is one decoded group telegram from the gateway.
type knxGroupEvent struct {
	Group   string
	APCI    int
	Payload []byte
}

// knxTunnelClient keeps one tunnelling connection alive. A client that loses
// the tunnel detaches its socket; the next operation reconnects with a fresh
// channel and sequence numbers restarting at zero, which is what knxd expects.
type knxTunnelClient struct {
	gateway string

	// mu guards the connection fields; handshakes run inside it, which
	// serialises reconnects and the send sequence on purpose.
	// channelValue and selfValue mirror channel and self as atomics so the
	// receive goroutine can validate and acknowledge gateway frames while a
	// sender holds mu waiting for the acknowledgement of its own frame.
	conn         *net.UDPConn
	channelValue atomic.Uint32
	selfValue    atomic.Uint32
	sequence     byte
	rxSeq        byte
	mu           sync.Mutex
	closing      bool
	done         chan struct{}

	acks    chan knxTunnellingAck
	control chan knxControlMessage

	// State replies have no sequence number. Only one probe may be in flight.
	// Keep their wait independent from telegrams on the shared tunnel.
	stateMu      sync.Mutex
	stateReplies chan knxControlMessage
	stateUntil   time.Time
	stateConn    *net.UDPConn

	waitMu  sync.Mutex
	waiters map[string][]chan []byte

	// eventFn receives every decoded group telegram on its own goroutine; the
	// device responder in the tests uses it to answer reads and record writes.
	eventMu sync.Mutex
	eventFn func(knxGroupEvent)
}

type knxTunnellingAck struct {
	channel  byte
	sequence byte
	status   byte
}

type knxControlMessage struct {
	conn    *net.UDPConn
	service uint16
	data    []byte
}

// newKNXTunnelClient prepares the client; the tunnel opens lazily on first use.
func newKNXTunnelClient(gateway string) *knxTunnelClient {
	client := &knxTunnelClient{
		gateway:      gateway,
		done:         make(chan struct{}),
		acks:         make(chan knxTunnellingAck, knxControlChannelSize),
		control:      make(chan knxControlMessage, knxControlChannelSize),
		stateReplies: make(chan knxControlMessage, knxControlChannelSize),
		waiters:      map[string][]chan []byte{},
	}
	// The heartbeat lives for the client, not one socket: a reconnect keeps the
	// same goroutine and it simply finds no connection until the next one opens.
	go client.heartbeatLoop()
	return client
}

// onEvent installs the group telegram callback; pass nil to detach.
func (c *knxTunnelClient) onEvent(fn func(knxGroupEvent)) {
	c.eventMu.Lock()
	c.eventFn = fn
	c.eventMu.Unlock()
}

// ensureConnected opens the tunnel when it is not usable yet.
func (c *knxTunnelClient) ensureConnected() error {
	return c.ensureSession(context.Background())
}

func (c *knxTunnelClient) ensureSession(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return errors.New("knx: tunnel closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.conn == nil {
		return c.connectLocked(ctx)
	}
	return nil
}

// connectLocked performs the CONNECT handshake; c.mu is held.
func (c *knxTunnelClient) connectLocked(ctx context.Context) error {
	gateway, err := net.ResolveUDPAddr("udp", c.gateway)
	if err != nil {
		return fmt.Errorf("knx: resolve gateway: %w", err)
	}
	conn, err := net.DialUDP("udp", nil, gateway)
	if err != nil {
		return fmt.Errorf("knx: open udp socket: %w", err)
	}
	c.conn = conn
	c.channelValue.Store(0)
	c.selfValue.Store(0)
	c.sequence = 0
	c.rxSeq = 0

	go c.receiveLoop(conn)

	c.drainIncoming()
	if err := c.write(conn, knxServiceConnectRequest, knxConnectRequestBody()); err != nil {
		c.detachSocketLocked(conn)
		return fmt.Errorf("knx: connect %s: %w", c.gateway, err)
	}
	response, err := c.awaitControl(ctx, conn, knxServiceConnectResponse, knxHandshakeTimeout)
	if err != nil {
		c.detachSocketLocked(conn)
		return fmt.Errorf("knx: connect %s: %w", c.gateway, err)
	}
	channel, status, individual, parseErr := parseConnectResponse(response.data)
	if parseErr != nil {
		c.detachSocketLocked(conn)
		return fmt.Errorf("knx: connect %s: %w", c.gateway, parseErr)
	}
	if status != 0 {
		c.detachSocketLocked(conn)
		return fmt.Errorf("knx: gateway refused tunnel with status 0x%02x", status)
	}
	c.channelValue.Store(uint32(channel))
	c.selfValue.Store(uint32(individual))
	return nil
}

// write frames one service payload and hands it to the socket.
func (c *knxTunnelClient) write(conn *net.UDPConn, service uint16, body []byte) error {
	if _, err := conn.Write(encodeServiceFrame(service, body)); err != nil {
		return fmt.Errorf("knx: send service 0x%04x: %w", service, err)
	}
	return nil
}

// encodeServiceFrame assembles the KNXnet/IP header around one payload.
func encodeServiceFrame(service uint16, body []byte) []byte {
	frame := make([]byte, 6, 6+len(body))
	frame[0], frame[1] = 0x06, 0x10
	frame[2], frame[3] = byte(service>>8), byte(service)
	frame[4], frame[5] = byte((6+len(body))>>8), byte(6+len(body))
	return append(frame, body...)
}

// knxConnectRequestBody builds control and data HPAI plus the tunnel CRI.
func knxConnectRequestBody() []byte {
	hpai := []byte{0x08, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	body := make([]byte, 0, 8+8+4)
	body = append(body, hpai...)
	body = append(body, hpai...)
	body = append(body, 0x04, 0x04, 0x02, 0x00)
	return body
}

// parseConnectResponse extracts channel, status and the assigned individual
// address. Also accept gateways that put the HPAI and CRD first.
func parseConnectResponse(data []byte) (channel, status byte, individual uint16, err error) {
	// A rejected CONNECT may contain only a channel and a non-zero status.
	if len(data) == 2 && data[1] != 0 {
		return data[0], data[1], 0, nil
	}
	if len(data) < 14 {
		return 0, 0, 0, errors.New("short connect response")
	}
	var crd []byte
	// Channel 8 is valid. The HPAI length alone cannot identify the layout.
	if data[0] == 0x08 && data[1] == 0x01 && data[8] == 0x04 && data[9] == 0x04 {
		channel, status, crd = data[12], data[13], data[8:12]
	} else {
		channel, status, crd = data[0], data[1], data[10:14]
	}
	if len(crd) == 4 {
		individual = uint16(crd[2])<<8 | uint16(crd[3])
	}
	return channel, status, individual, nil
}

// receiveLoop reads the socket until it closes and dispatches the frames.
func (c *knxTunnelClient) receiveLoop(conn *net.UDPConn) {
	buffer := make([]byte, 1024)
	for {
		read, _, err := conn.ReadFromUDP(buffer)
		if err != nil {
			return
		}
		c.dispatch(conn, buffer[:read])
	}
}

// dispatch routes one datagram to its consumer.
func (c *knxTunnelClient) dispatch(conn *net.UDPConn, frame []byte) {
	if len(frame) < 6 || frame[0] != 0x06 || frame[1] != 0x10 {
		return
	}
	service := uint16(frame[2])<<8 | uint16(frame[3])
	body := frame[6:]
	switch service {
	case knxServiceTunnellingAck:
		if len(body) != 4 || body[0] != 0x04 {
			return
		}
		select {
		case c.acks <- knxTunnellingAck{channel: body[1], sequence: body[2], status: body[3]}:
		default:
		}
	case knxServiceConnectResponse, knxServiceConnectionStateResponse, knxServiceDisconnectResponse:
		queue := c.control
		if service == knxServiceConnectionStateResponse {
			queue = c.stateReplies
		}
		// receiveLoop reuses its read buffer as soon as dispatch returns.
		select {
		case queue <- knxControlMessage{conn: conn, service: service, data: bytes.Clone(body)}:
		default:
		}
	case knxServiceTunnellingRequest:
		c.handleGatewayTunnellingRequest(conn, body)
	case knxServiceDisconnectRequest:
		// The gateway reclaims the channel; confirm and drop the socket.
		if len(body) >= 2 && body[0] == c.currentChannel() {
			_ = c.write(conn, knxServiceDisconnectResponse, []byte{body[0], 0x00})
			c.markBroken()
		}
	}
}

// handleGatewayTunnellingRequest acknowledges the gateway's data frame and
// forwards fresh group telegrams to waiters and the event callback. Repeated
// sequence numbers only get the acknowledgement so the gateway stops resending.
func (c *knxTunnelClient) handleGatewayTunnellingRequest(conn *net.UDPConn, body []byte) {
	// This runs on the receive goroutine: it must never take c.mu, because a
	// sender holds that lock while waiting for the tunnelling ack of the very
	// frame whose echo or ack this goroutine still has to process.
	if len(body) < 5 || body[0] != 0x04 || body[1] != c.currentChannel() {
		return
	}
	channel, sequence := body[1], body[2]
	if c.write(conn, knxServiceTunnellingAck, []byte{0x04, channel, sequence, 0x00}) != nil {
		c.markBroken()
		return
	}
	src, dst, apci, payload, group, ok := parseGroupCEMI(body[4:])
	if !ok || src == c.currentSelf() || !c.claimRxSequence(sequence) {
		return
	}
	if group {
		event := knxGroupEvent{Group: formatKNXGroupAddress(dst), APCI: apci, Payload: payload}
		c.deliver(event)
	}
}

// claimRxSequence reports whether a receive sequence is fresh; duplicates and
// far-out-of-order frames return false. The gateway retransmits anything that
// went unacknowledged, so gaps heal themselves.
func (c *knxTunnelClient) claimRxSequence(sequence byte) bool {
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	if sequence == c.rxSeq {
		c.rxSeq++
		return true
	}
	return false
}

// deliver pushes the event to waiting reads and the event callback.
func (c *knxTunnelClient) deliver(event knxGroupEvent) {
	c.eventMu.Lock()
	handler := c.eventFn
	c.eventMu.Unlock()
	if handler != nil {
		go handler(event)
	}
	if event.APCI != knxAPCIGroupResponse {
		return
	}
	c.waitMu.Lock()
	waiters := c.waiters[event.Group]
	delete(c.waiters, event.Group)
	c.waitMu.Unlock()
	for _, waiter := range waiters {
		select {
		case waiter <- event.Payload:
		default:
		}
	}
}

// heartbeatLoop keeps the tunnel alive and drops it when the gateway stops
// answering. The next operation reconnects.
func (c *knxTunnelClient) heartbeatLoop() {
	ticker := time.NewTicker(knxHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		_ = c.checkTunnel(context.Background(), false)
	}
}

// A manual probe may establish a new session. A keepalive never opens one.
func (c *knxTunnelClient) checkTunnel(ctx context.Context, manual bool) error {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.closing || c.conn == nil {
		c.mu.Unlock()
		if manual {
			return c.ensureSession(ctx)
		}
		return nil
	}
	conn, channel := c.conn, c.currentChannel()
	c.mu.Unlock()

	// If a caller left before the gateway's response window ended, consume
	// that reply (or let the window expire) before sending the next request.
	const response = knxServiceConnectionStateResponse
	if remaining := time.Until(c.stateUntil); c.stateConn == conn && remaining > 0 {
		_, _ = c.awaitControl(ctx, conn, response, remaining)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	for range len(c.stateReplies) {
		<-c.stateReplies
	}
	body := append([]byte{channel, 0x00}, knxZeroHPAI()...)
	err := c.write(conn, knxServiceConnectionStateRequest, body)
	if err == nil {
		c.stateConn, c.stateUntil = conn, time.Now().Add(knxAckTimeout)
		var message knxControlMessage
		message, err = c.awaitControl(ctx, conn, response, knxAckTimeout)
		if err == nil {
			c.stateUntil = time.Time{}
			switch {
			case len(message.data) != 2 || message.data[0] != channel:
				err = errors.New("knx: heartbeat response channel mismatch")
			case message.data[1] != 0:
				err = fmt.Errorf("knx: heartbeat status 0x%02x", message.data[1])
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != conn {
		return errors.New("knx: tunnel changed during check")
	}
	// Cancelling a check must not close the session used by an active Stream.
	if err != nil && ctx.Err() == nil && (!manual || c.stateUntil.IsZero()) {
		c.detachSocketLocked(conn)
	}
	return err
}

// markBroken drops the socket so the next operation reconnects.
func (c *knxTunnelClient) markBroken() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.detachSocketLocked(c.conn)
	}
}

// detachSocketLocked closes one socket incarnation and detaches it if current.
func (c *knxTunnelClient) detachSocketLocked(conn *net.UDPConn) {
	if c.conn == conn {
		c.conn = nil
	}
	_ = conn.Close()
}

// currentChannel reads the connection channel atomically; the receive
// goroutine depends on this staying lock-free.
func (c *knxTunnelClient) currentChannel() byte {
	return byte(c.channelValue.Load())
}

// currentSelf reads the gateway-assigned individual address atomically.
func (c *knxTunnelClient) currentSelf() uint16 {
	return uint16(c.selfValue.Load())
}

// knxZeroHPAI returns the NAT-agnostic control endpoint knxd accepts.
func knxZeroHPAI() []byte {
	return []byte{0x08, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
}

// drainIncoming drops stale acknowledgements and control messages so a fresh
// handshake or send never matches leftovers of an earlier exchange.
func (c *knxTunnelClient) drainIncoming() {
	for {
		select {
		case <-c.control:
		case <-c.acks:
		default:
			return
		}
	}
}

// awaitControl waits for one service response on the shared control queue,
// discarding anything else that arrives in the meantime.
func (c *knxTunnelClient) awaitControl(ctx context.Context, conn *net.UDPConn, service uint16, timeout time.Duration) (knxControlMessage, error) {
	queue := c.control
	if service == knxServiceConnectionStateResponse {
		queue = c.stateReplies
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return knxControlMessage{}, ctx.Err()
		case <-c.done:
			return knxControlMessage{}, errors.New("knx: tunnel closed")
		case message := <-queue:
			if message.conn == conn && message.service == service {
				return message, nil
			}
		case <-timer.C:
			return knxControlMessage{}, fmt.Errorf("no response for service 0x%04x", service)
		}
	}
}

// sendTunnelling frames one cEMI message, waits for the tunnelling ack and
// retransmits once when the gateway stays silent.
func (c *knxTunnelClient) sendTunnelling(cemi []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return errors.New("knx: tunnel closed")
	}
	if c.conn == nil {
		return errKNXNotSent
	}
	conn, channel := c.conn, c.currentChannel()
	sequence := c.sequence
	body := make([]byte, 0, 4+len(cemi))
	body = append(body, 0x04, channel, sequence, 0x00)
	body = append(body, cemi...)

	c.drainIncoming()
	if _, err := conn.Write(encodeServiceFrame(knxServiceTunnellingRequest, body)); err != nil {
		c.detachSocketLocked(conn)
		return fmt.Errorf("%w: %v", errKNXNotSent, err)
	}
	resend := false
	for {
		ack, err := c.awaitAck(channel, sequence)
		if err == nil {
			c.sequence++
			if ack.status != 0 {
				return fmt.Errorf("knx: gateway rejected frame with status 0x%02x", ack.status)
			}
			return nil
		}
		if !resend {
			// The gateway may have missed the frame; the retry carries the
			// same sequence, so late duplicate acks stay harmless.
			resend = true
			if _, err := conn.Write(encodeServiceFrame(knxServiceTunnellingRequest, body)); err != nil {
				c.detachSocketLocked(conn)
				return fmt.Errorf("%w: %v", errKNXNotSent, err)
			}
			continue
		}
		// Neither attempt was acknowledged. The frame may still reach the bus,
		// so the connection is dropped and the caller decides about replays.
		c.detachSocketLocked(conn)
		return fmt.Errorf("knx: no tunnelling ack for sequence %d", sequence)
	}
}

// awaitAck blocks for the tunnelling ack of one sequence, ignoring stale ones.
func (c *knxTunnelClient) awaitAck(channel, sequence byte) (knxTunnellingAck, error) {
	timer := time.NewTimer(knxAckTimeout)
	defer timer.Stop()
	for {
		select {
		case ack := <-c.acks:
			if ack.channel == channel && ack.sequence == sequence {
				return ack, nil
			}
		case <-timer.C:
			return knxTunnellingAck{}, errors.New("knx: tunnelling ack timeout")
		}
	}
}

// ReadGroup sends a GroupValueRead and waits for the matching response.
func (c *knxTunnelClient) ReadGroup(ctx context.Context, group string, timeout time.Duration) ([]byte, error) {
	address, err := parseKNXGroupAddress(group)
	if err != nil {
		return nil, err
	}
	// Use the same three-level key as the inbound telegram, including for padded addresses.
	group = formatKNXGroupAddress(address)
	if err := c.ensureSession(ctx); err != nil {
		return nil, wireFailure(wireUnavailable, err)
	}
	waiter := make(chan []byte, 1)
	c.waitMu.Lock()
	c.waiters[group] = append(c.waiters[group], waiter)
	c.waitMu.Unlock()
	cleanup := func() {
		c.waitMu.Lock()
		entries := c.waiters[group]
		for i, entry := range entries {
			if entry == waiter {
				c.waiters[group] = append(entries[:i], entries[i+1:]...)
				break
			}
		}
		if len(c.waiters[group]) == 0 {
			delete(c.waiters, group)
		}
		c.waitMu.Unlock()
	}
	if err := c.sendTunnelling(buildGroupCEMI(knxAPCIGroupRead, address, nil)); err != nil {
		cleanup()
		return nil, knxSendFailure(err)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case data := <-waiter:
		return data, nil
	case <-timer.C:
		cleanup()
		return nil, wireFailure(wireUnavailable, fmt.Errorf("knx: no response for group %s", group))
	case <-ctx.Done():
		cleanup()
		return nil, wireFailure(wireUnavailable, ctx.Err())
	}
}

// WriteGroup sends a GroupValueWrite. Once the frame reached the socket its
// fate is unknown, so failures carry that instead of inviting a replay.
func (c *knxTunnelClient) WriteGroup(group string, data []byte) error {
	if err := c.ensureConnected(); err != nil {
		return wireFailure(wireUnavailable, err)
	}
	if err := c.sendGroupRequest(knxAPCIGroupWrite, group, data); err != nil {
		return knxSendFailure(err)
	}
	return nil
}

// sendGroupRequest encodes and transmits one group service request.
func (c *knxTunnelClient) sendGroupRequest(apci int, group string, payload []byte) error {
	address, err := parseKNXGroupAddress(group)
	if err != nil {
		return err
	}
	return c.sendTunnelling(buildGroupCEMI(apci, address, payload))
}

// knxSendFailure maps send outcomes onto the wire failure codes. A frame that
// never left the host is retryable; anything sent is result-unknown.
func knxSendFailure(err error) error {
	if errors.Is(err, errKNXNotSent) {
		return wireFailure(wireUnavailable, err)
	}
	return wireFailure(wireResultUnknown, err)
}

// Close takes the tunnel down politely and stops all activity.
func (c *knxTunnelClient) Close() error {
	c.mu.Lock()
	if c.closing {
		conn := c.conn
		c.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		return nil
	}
	c.closing = true
	close(c.done)
	conn, channel := c.conn, c.currentChannel()
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		// Best-effort disconnect; the gateway reaps stale channels anyway.
		body := append([]byte{channel, 0x00}, knxZeroHPAI()...)
		_, _ = conn.Write(encodeServiceFrame(knxServiceDisconnectRequest, body))
		_ = conn.Close()
	}
	return nil
}

// parseKNXGroupAddress accepts the three notations of a group address: three
// level 1/2/3 with ranges 0..31, 0..7 and 0..255, two level main/sub with
// 0..31 and 0..2047, and a free decimal 0..65535.
func parseKNXGroupAddress(group string) (uint16, error) {
	if group == "" {
		return 0, wireFailure(wireProtocolFailed, errors.New("knx: empty group address"))
	}
	parts := strings.Split(group, "/")
	switch len(parts) {
	case 3:
		main, err := knxAddressPart(parts[0], 31)
		if err != nil {
			return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: group %q: %v", group, err))
		}
		middle, err := knxAddressPart(parts[1], 7)
		if err != nil {
			return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: group %q: %v", group, err))
		}
		sub, err := knxAddressPart(parts[2], 255)
		if err != nil {
			return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: group %q: %v", group, err))
		}
		return uint16(main)<<11 | uint16(middle)<<8 | uint16(sub), nil
	case 2:
		main, err := knxAddressPart(parts[0], 31)
		if err != nil {
			return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: group %q: %v", group, err))
		}
		sub, err := knxAddressPart(parts[1], 2047)
		if err != nil {
			return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: group %q: %v", group, err))
		}
		return uint16(main)<<11 | uint16(sub), nil
	case 1:
		value, err := strconv.ParseUint(parts[0], 10, 16)
		if err != nil {
			return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: group %q: %v", group, err))
		}
		return uint16(value), nil
	default:
		return 0, wireFailure(wireProtocolFailed, fmt.Errorf("knx: invalid group address %q", group))
	}
}

// knxAddressPart parses one address component within its inclusive range.
func knxAddressPart(part string, maximum uint64) (uint64, error) {
	value, err := strconv.ParseUint(strings.TrimSpace(part), 10, 32)
	if err != nil {
		return 0, err
	}
	if value > maximum {
		return 0, fmt.Errorf("component %q out of range 0..%d", part, maximum)
	}
	return value, nil
}

// formatKNXGroupAddress renders a group address in the three level notation.
func formatKNXGroupAddress(address uint16) string {
	return fmt.Sprintf("%d/%d/%d", address>>11, (address>>8)&7, address&255)
}

// buildGroupCEMI packs one group service request as an L_Data.req frame. The
// source address is zero because the gateway stamps its own assignment.
func buildGroupCEMI(apci int, address uint16, payload []byte) []byte {
	tpdu := make([]byte, 2, 2+len(payload))
	tpdu[0] = 0x00
	tpdu[1] = byte(apci) << 6
	tpdu = append(tpdu, payload...)
	cemi := make([]byte, 0, 8+len(tpdu))
	cemi = append(cemi,
		knxCemiLDataReq, // L_Data.req
		0x00,            // no additional information
		0xBC,            // control 1: standard frame, low priority, confirmation wanted
		0xE0,            // control 2: group address, six hop count
		0x00, 0x00,      // source address, filled by the gateway
		byte(address>>8), byte(address),
		byte(len(tpdu)-1), // NPDU length is TPDU length minus one
	)
	cemi = append(cemi, tpdu...)
	return cemi
}

// parseGroupCEMI decodes an inbound L_Data frame. It reports whether the frame
// carries a group service this client routes on.
func parseGroupCEMI(data []byte) (src, dst uint16, apci int, payload []byte, group bool, ok bool) {
	if len(data) < 8 {
		return 0, 0, 0, nil, false, false
	}
	switch data[0] {
	case knxCemiLDataReq, knxCemiLDataCon, knxCemiLDataInd:
	default:
		return 0, 0, 0, nil, false, false
	}
	pos := 2 + int(data[1]) // skip the additional information block
	if len(data) < pos+7 {
		return 0, 0, 0, nil, false, false
	}
	if data[pos+1]&0x80 == 0 {
		return 0, 0, 0, nil, false, false // destination is individual, not a group
	}
	src = uint16(data[pos+2])<<8 | uint16(data[pos+3])
	dst = uint16(data[pos+4])<<8 | uint16(data[pos+5])
	npdu := int(data[pos+6])
	if npdu < 1 || len(data) < pos+8+npdu {
		return 0, 0, 0, nil, false, false
	}
	tpdu := data[pos+7 : pos+8+npdu]
	if len(tpdu) < 2 || tpdu[0]>>6 != 0 {
		return 0, 0, 0, nil, false, false
	}
	apci = int(tpdu[1]) >> 6
	low := tpdu[1] & 0x3F
	if npdu >= 2 {
		payload = tpdu[2:]
	} else {
		// A one-octet TPDU carries the six bit payload in the APCI octet.
		// Zero is a valid boolean value, not a missing payload.
		payload = []byte{low}
	}
	return src, dst, apci, payload, true, true
}
