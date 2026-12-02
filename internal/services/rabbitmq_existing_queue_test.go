package services

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// existingQueuesBroker is a minimal AMQP 0-9-1 broker whose queues in
// `existing` were created with arguments the gateway no longer declares, as a
// broker that ran an older version (OPS-584: user_messages with
// x-message-ttl=300000 while the code declares 1200000). Like RabbitMQ, it
// closes the channel with 406 PRECONDITION_FAILED on a redeclaration of one of
// those queues, answers a passive declare of a missing queue with 404
// NOT_FOUND, and creates the queues declared for the first time.
type existingQueuesBroker struct {
	mu       sync.Mutex
	existing map[string]bool
	declared []string // non-passive declares the broker accepted
	refused  []string // non-passive declares refused with 406
}

func startExistingQueuesBroker(t *testing.T, existing ...string) (*existingQueuesBroker, string) {
	t.Helper()

	b := &existingQueuesBroker{existing: map[string]bool{}}
	for _, q := range existing {
		b.existing[q] = true
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var wg sync.WaitGroup
	var connsMu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, conn)
			connsMu.Unlock()
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				b.serve(c)
			}(conn)
		}
	}()

	return b, ln.Addr().String()
}

func (b *existingQueuesBroker) snapshot() (declared, refused []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.declared...), append([]string(nil), b.refused...)
}

// queueDeclare decides the answer to a queue.declare. The method arguments are
// a reserved short, the queue name as a short string and then the flags octet,
// whose lowest bit is `passive`.
func (b *existingQueuesBroker) queueDeclare(args []byte) *bytes.Buffer {
	name := queueNameFromDeclare(args)
	passive := false
	if flags := 3 + len(name); len(args) > flags {
		passive = args[flags]&1 == 1
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	switch {
	case passive && !b.existing[name]:
		return channelCloseMethod(404, "NOT_FOUND - no queue '"+name+"' in vhost '/'", 50, 10)
	case !passive && b.existing[name]:
		b.refused = append(b.refused, name)
		return channelCloseMethod(406, "PRECONDITION_FAILED - inequivalent arg 'x-message-ttl' for queue '"+name+"' in vhost '/': received '1200000' but current is '300000'", 50, 10)
	case !passive:
		b.existing[name] = true
		b.declared = append(b.declared, name)
	}

	reply := amqpMethod(50, 11) // queue.declare-ok
	writeShortStr(reply, name)
	_ = binary.Write(reply, binary.BigEndian, uint32(0))
	_ = binary.Write(reply, binary.BigEndian, uint32(0))
	return reply
}

// channelCloseMethod builds a channel.close sent by the broker.
func channelCloseMethod(code uint16, text string, classID, methodID uint16) *bytes.Buffer {
	m := amqpMethod(20, 40)
	_ = binary.Write(m, binary.BigEndian, code)
	writeShortStr(m, text)
	_ = binary.Write(m, binary.BigEndian, classID)
	_ = binary.Write(m, binary.BigEndian, methodID)
	return m
}

func (b *existingQueuesBroker) serve(c net.Conn) {
	r := bufio.NewReader(c)

	header := make([]byte, 8)
	if _, err := io.ReadFull(r, header); err != nil || !bytes.Equal(header, []byte("AMQP\x00\x00\x09\x01")) {
		return
	}

	start := amqpMethod(10, 10) // connection.start
	start.WriteByte(0)
	start.WriteByte(9)
	writeLongStr(start, "")
	writeLongStr(start, "PLAIN")
	writeLongStr(start, "en_US")
	if writeFrame(c, amqpFrameMethod, 0, start.Bytes()) != nil {
		return
	}

	for {
		frameType, channel, payload, err := readFrame(r)
		if err != nil {
			return
		}
		if frameType != amqpFrameMethod || len(payload) < 4 {
			continue
		}

		classID := binary.BigEndian.Uint16(payload[0:2])
		methodID := binary.BigEndian.Uint16(payload[2:4])
		args := payload[4:]

		var reply *bytes.Buffer
		switch {
		case classID == 10 && methodID == 11: // connection.start-ok
			reply = amqpMethod(10, 30) // connection.tune
			_ = binary.Write(reply, binary.BigEndian, uint16(2047))
			_ = binary.Write(reply, binary.BigEndian, uint32(131072))
			_ = binary.Write(reply, binary.BigEndian, uint16(0))
		case classID == 10 && methodID == 31: // connection.tune-ok
		case classID == 10 && methodID == 40: // connection.open
			reply = amqpMethod(10, 41)
			writeShortStr(reply, "")
		case classID == 10 && methodID == 50: // connection.close
			reply = amqpMethod(10, 51)
		case classID == 20 && methodID == 10: // channel.open
			reply = amqpMethod(20, 11)
			writeLongStr(reply, "")
		case classID == 20 && methodID == 40: // channel.close from the client
			reply = amqpMethod(20, 41)
		case classID == 20 && methodID == 41: // channel.close-ok for a broker close
		case classID == 60 && methodID == 10: // basic.qos
			reply = amqpMethod(60, 11)
		case classID == 40 && methodID == 10: // exchange.declare
			reply = amqpMethod(40, 11)
		case classID == 50 && methodID == 10: // queue.declare
			reply = b.queueDeclare(args)
		case classID == 50 && methodID == 20: // queue.bind
			reply = amqpMethod(50, 21)
		default:
			return
		}

		if reply != nil {
			if writeFrame(c, amqpFrameMethod, channel, reply.Bytes()) != nil {
				return
			}
		}
	}
}

// OPS-584: the gateway and the worker must start against a broker whose
// user_messages queue was created with another x-message-ttl, keeping that
// queue as it is, and still create the queues that are missing.
func TestNewRabbitMQService_KeepsExistingQueueWithOtherArguments(t *testing.T) {
	cfg := newTestRabbitMQConfig("")
	cfg.RabbitMQ.UserQueue = "user_messages"
	cfg.RabbitMQ.UserMessagesQueue = "user_messages"

	broker, addr := startExistingQueuesBroker(t, "user_messages")
	cfg.RabbitMQ.URL = "amqp://gateway:" + testRabbitMQPassword + "@" + addr + "/"
	logger, buf := newBufferLogger()

	svc, err := NewRabbitMQService(cfg, logger)
	require.NoError(t, err, "start must not fail on an existing queue with other arguments")
	t.Cleanup(func() { _ = svc.Close() })

	declared, refused := broker.snapshot()
	assert.Empty(t, refused, "the existing queue must not be redeclared with other arguments")
	assert.NotContains(t, declared, "user_messages", "the existing queue keeps its arguments")
	assert.ElementsMatch(t, []string{
		"danfe_processing",
		"user_messages_dlq",
		"danfe_processing_dlq",
	}, declared, "the missing queues are still created")
	assert.Contains(t, buf.String(), "RabbitMQ queue already exists, keeping its current arguments")
	assert.NotContains(t, buf.String(), "PRECONDITION_FAILED")
}

// A second start against the same broker finds every queue and declares none.
func TestNewRabbitMQService_RestartDeclaresNoQueue(t *testing.T) {
	broker, addr := startExistingQueuesBroker(t)
	url := "amqp://gateway:" + testRabbitMQPassword + "@" + addr + "/"

	first, err := NewRabbitMQService(newTestRabbitMQConfig(url), discardLogger())
	require.NoError(t, err)
	require.NoError(t, first.Close())
	declaredFirst, _ := broker.snapshot()
	require.NotEmpty(t, declaredFirst)

	second, err := NewRabbitMQService(newTestRabbitMQConfig(url), discardLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	declared, refused := broker.snapshot()
	assert.Empty(t, refused)
	assert.Equal(t, declaredFirst, declared, "a restart must not redeclare the queues it created")
}

func discardLogger() *logrus.Logger {
	logger, _ := newBufferLogger()
	logger.SetOutput(io.Discard)
	return logger
}
