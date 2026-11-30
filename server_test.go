package porthos

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/streadway/amqp"
)

type failingAMQPConnection struct {
	err       error
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *failingAMQPConnection) Channel() (*amqp.Channel, error) {
	return nil, c.err
}

func (c *failingAMQPConnection) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (*failingAMQPConnection) NotifyClose(receiver chan *amqp.Error) chan *amqp.Error {
	return receiver
}

func TestTopologyBackoffAndReset(t *testing.T) {
	var retry topologyRetry
	defer retry.reset()
	failFast := func() { t.Error("unexpected timeout") }
	var timer *time.Timer
	for i, seconds := range []int{1, 2, 4, 8, 16, 30, 30, 30} {
		delay := retry.nextDelay(time.Hour, failFast)
		if delay != time.Duration(seconds)*time.Second {
			t.Fatalf("failure %d: got %v, want %ds", i+1, delay, seconds)
		}
		if i == 0 {
			timer = retry.timer
		} else if retry.timer != timer {
			t.Fatal("another failure restarted the deadline")
		}
	}
	retry.reset()
	if timer.Stop() {
		t.Fatal("recovery left the fail-fast timer running")
	}
	delay := retry.nextDelay(time.Hour, failFast)
	if delay != time.Second || retry.timer == timer {
		t.Fatal("new outage did not start with a fresh deadline and a one-second delay")
	}
}

func TestTopologyDiscardClosedConnection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		stale bool
		close bool
	}{
		{"ErrClosed", amqp.ErrClosed, false, true},
		{"peer 504", &amqp.Error{Code: 504, Reason: "closed by peer"}, false, true},
		{"precondition", &amqp.Error{Code: 406}, false, false},
		{"untyped", errors.New("504"), false, false},
		{"already replaced", amqp.ErrClosed, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := &failingAMQPConnection{closed: make(chan struct{})}
			b := &Broker{connection: failed, connected: true, stopping: make(chan struct{})}
			defer b.Close()
			if tc.stale {
				b.connection = &failingAMQPConnection{closed: make(chan struct{})}
			}
			b.discardClosedConnection(failed, tc.err)
			if (b.retryTimer != nil) != tc.close {
				t.Fatalf("recovery deadline armed = %t, want %t", b.retryTimer != nil, tc.close)
			}
			connected := b.IsConnected()
			if connected == tc.close {
				t.Fatalf("connected = %t, want %t", connected, !tc.close)
			}
			select {
			case <-b.connection.(*failingAMQPConnection).closed:
				if !tc.close {
					t.Fatal("closed a healthy connection")
				}
			default:
				if tc.close {
					t.Fatal("left the failed connection open")
				}
			}
		})
	}
}

func TestTopologyDeadline(t *testing.T) {
	const child = "PORTHOS_TEST_TOPOLOGY_DEADLINE"
	mode := os.Getenv(child)
	if mode == "closed" || mode == "precondition" {
		conn := &failingAMQPConnection{err: amqp.ErrClosed, closed: make(chan struct{})}
		if mode == "precondition" {
			conn.err = &amqp.Error{Code: 406}
		}
		s := &server{broker: &Broker{connection: conn, connected: true}, stopping: make(chan struct{})}
		s.serve(2 * time.Second)
		return
	}

	for mode, wantAttempts := range map[string]int{"closed": 1, "precondition": 2} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTopologyDeadline$")
			cmd.Env = append(os.Environ(), child+"="+mode)
			out, err := cmd.CombinedOutput()
			exitErr, ok := err.(*exec.ExitError)
			if !ok || exitErr.ExitCode() != 1 {
				t.Fatalf("expected fatal exit (1), got %v: %s", err, out)
			}
			attempts := bytes.Count(out, []byte("Topology setup failed"))
			if attempts != wantAttempts || bytes.Count(out, []byte("Topology unavailable")) != 1 {
				t.Fatalf("expected %d failure logs and one fatal deadline: %s", wantAttempts, out)
			}
		})
	}
}

func TestTopologyRecoveryShutdown(t *testing.T) {
	conn := &failingAMQPConnection{err: amqp.ErrClosed, closed: make(chan struct{})}
	b := &Broker{connection: conn, connected: true, stopping: make(chan struct{})}
	defer b.Close()
	_, err := NewServer(b, "test", Options{})
	if err != amqp.ErrClosed || !b.IsConnected() {
		t.Fatalf("initial setup must return the original error without forcing a reconnect: %v", err)
	}

	s := &server{broker: b, stopping: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		s.ListenAndServe()
		close(done)
	}()
	select {
	case <-conn.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("topology failure did not force a disconnect")
	}
	s.Shutdown()
	<-done
}
