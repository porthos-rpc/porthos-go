package porthos

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/streadway/amqp"
)

type lostBrokerConnection struct{ failingAMQPConnection }

func (*lostBrokerConnection) NotifyClose(receiver chan *amqp.Error) chan *amqp.Error {
	close(receiver)
	return receiver
}

func TestBrokerReconnectDeadline(t *testing.T) {
	const child = "PORTHOS_TEST_BROKER_DEADLINE"
	const retryWaitTimeout = 200 * time.Millisecond
	mode := os.Getenv(child)
	if mode == "handshake" || mode == "retry-wait" {
		b := &Broker{
			connection: &lostBrokerConnection{}, connected: true, stopping: make(chan struct{}),
			config: Config{ReconnectInterval: time.Hour},
		}
		if mode == "handshake" {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			b.url = "amqp://" + listener.Addr().String() + "/"
			go b.handleConnectionClose()
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var header [8]byte
			_, err = io.ReadFull(conn, header[:])
			if err != nil || string(header[:4]) != "AMQP" {
				t.Fatalf("missing AMQP handshake: %v", err)
			}
			fmt.Println("AMQP handshake pending")
			select {}
		}
		b.m.Lock()
		b.startRecoveryLocked(retryWaitTimeout)
		b.m.Unlock()
		b.reconnect(brokerReconnectTimeout, func(string) (*amqp.Connection, error) { return nil, amqp.ErrClosed })
		t.Fatal("recovery returned instead of exiting")
	}

	for _, tc := range []struct {
		mode string
		wait time.Duration
	}{{"handshake", 15 * time.Second}, {"retry-wait", retryWaitTimeout}} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.wait+5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBrokerReconnectDeadline$")
			cmd.Env = append(os.Environ(), child+"="+tc.mode)
			start := time.Now()
			out, err := cmd.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != 1 || time.Since(start) < tc.wait || ctx.Err() != nil {
				t.Fatalf("expected exit 1 after %s; got %v in %s: %s", tc.wait, err, time.Since(start), out)
			}
			if tc.mode == "handshake" && !bytes.Contains(out, []byte("AMQP handshake pending")) {
				t.Fatalf("did not reach AMQP handshake: %s", out)
			}
			fatal := fmt.Sprintf("Broker reconnection timed out after %s", tc.wait)
			if bytes.Count(out, []byte("[PORTHOS]")) != 2 || !bytes.Contains(out, []byte(fatal)) {
				t.Fatalf("expected only disconnect and timeout logs: %s", out)
			}
		})
	}
}

func TestBrokerReconnectRecovers(t *testing.T) {
	b := &Broker{stopping: make(chan struct{}), connected: true, config: Config{ReconnectInterval: time.Millisecond}}
	notify := b.NotifyReestablish()
	for i := 0; i < 2; i++ {
		conn := new(amqp.Connection)
		var outageTimer *time.Timer
		attempts := 0
		recovered := b.reconnect(time.Second, func(string) (*amqp.Connection, error) {
			attempts++
			if attempts == 1 {
				outageTimer = b.retryTimer
			}
			if b.IsConnected() {
				t.Fatal("broker was marked connected during redial")
			}
			if attempts < 3 {
				return nil, amqp.ErrClosed
			}
			return conn, nil
		})
		current, connected := b.currentConnection()
		if !recovered || !connected || current != conn || attempts != 3 {
			t.Fatal("did not install the recovered connection")
		}
		if outageTimer == nil || outageTimer.Stop() || b.retryTimer != nil {
			t.Fatal("recovery did not cancel and clear the previous deadline")
		}
	}
	select {
	case <-notify:
	default:
		t.Fatal("missing reconnect notification")
	}
}

func TestBrokerCloseDuringReconnect(t *testing.T) {
	conn := &failingAMQPConnection{closed: make(chan struct{})}
	b := &Broker{
		connection: conn, connected: true, stopping: make(chan struct{}),
		config: Config{ReconnectInterval: time.Hour},
	}
	attempted := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		done <- b.reconnect(time.Second, func(string) (*amqp.Connection, error) {
			close(attempted)
			return nil, amqp.ErrClosed
		})
	}()
	<-attempted
	b.Close()
	b.Close()
	select {
	case recovered := <-done:
		if recovered || b.IsConnected() {
			t.Fatal("closed broker reported a reconnection")
		}
	case <-time.After(time.Second):
		t.Fatal("closing the broker did not interrupt the retry wait")
	}
}
