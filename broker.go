package porthos

import (
	"errors"
	"log"
	"net"
	"sync"
	"time"

	"github.com/streadway/amqp"
)

var (
	ErrBrokerNotConnected = errors.New("Broker not connected to server.")
)

const brokerReconnectTimeout = 15 * time.Second

type brokerConnection interface {
	Channel() (*amqp.Channel, error)
	Close() error
	NotifyClose(chan *amqp.Error) chan *amqp.Error
}

// Broker holds an implementation-specific connection. If an unexpected disconnect
// lasts 15 seconds, the process exits rather than retrying indefinitely.
type Broker struct {
	config       Config
	connection   brokerConnection
	m            sync.Mutex
	url          string
	stopping     chan struct{}
	retryTimer   *time.Timer
	connected    bool
	reestablishs []chan bool
}

// Config to be used when creating a new connection.
type Config struct {
	ReconnectInterval time.Duration
	DialTimeout       time.Duration
}

// NewBroker creates a new instance of AMQP connection.
func NewBroker(amqpURL string) (*Broker, error) {
	return NewBrokerConfig(amqpURL, Config{
		ReconnectInterval: 1 * time.Second,
		DialTimeout:       30 * time.Second,
	})
}

// NewBrokerConfig returns an AMQP Connection.
func NewBrokerConfig(amqpURL string, config Config) (*Broker, error) {
	conn, err := amqp.DialConfig(amqpURL, amqp.Config{
		Dial: func(network, addr string) (net.Conn, error) {
			return net.DialTimeout(network, addr, config.DialTimeout)
		},
	})

	if err != nil {
		return nil, err
	}

	b := &Broker{
		connection: conn,
		url:        amqpURL,
		config:     config,
		stopping:   make(chan struct{}),
		connected:  true,
	}

	go b.handleConnectionClose()

	return b, nil
}

// Close the broker connection and stop reconnecting.
func (b *Broker) Close() {
	b.m.Lock()
	select {
	case <-b.stopping:
		b.m.Unlock()
		return
	default:
		close(b.stopping)
	}
	if b.retryTimer != nil {
		b.retryTimer.Stop()
		b.retryTimer = nil
	}
	b.connected = false
	conn := b.connection
	b.m.Unlock()
	conn.Close()
}

// NotifyConnectionClose writes in the returned channel when the connection with the broker closes.
func (b *Broker) NotifyConnectionClose() <-chan error {
	ch := make(chan error)

	go func() {
		conn, _ := b.currentConnection()
		ch <- <-conn.NotifyClose(make(chan *amqp.Error, 1))
	}()

	return ch
}

// NotifyReestablish signals reconnection. An unread signal also covers subsequent reconnections.
func (b *Broker) NotifyReestablish() <-chan bool {
	receiver := make(chan bool, 1)

	b.m.Lock()
	b.reestablishs = append(b.reestablishs, receiver)
	b.m.Unlock()

	return receiver
}

// WaitUntilConnectionCloses holds the execution until the connection closes.
func (b *Broker) WaitUntilConnectionCloses() {
	<-b.NotifyConnectionClose()
}

func (b *Broker) IsConnected() bool {
	b.m.Lock()
	defer b.m.Unlock()

	return b.connected
}

func (b *Broker) currentConnection() (brokerConnection, bool) {
	b.m.Lock()
	defer b.m.Unlock()

	return b.connection, b.connected
}

func (b *Broker) discardClosedConnection(failed brokerConnection, err error) {
	// In the pinned AMQP client, ErrClosed is itself a *amqp.Error with code 504.
	amqpErr, ok := err.(*amqp.Error)
	if !ok || amqpErr.Code != amqp.ChannelError {
		return
	}

	b.m.Lock()
	// A delayed channel error must not disconnect a replacement connection.
	if b.connection != failed || !b.startRecoveryLocked(brokerReconnectTimeout) {
		b.m.Unlock()
		return
	}
	b.m.Unlock()

	failed.Close()
}

func (b *Broker) openChannel() (*amqp.Channel, error) {
	conn, _ := b.currentConnection()
	return conn.Channel()
}

func (b *Broker) handleConnectionClose() {
	for {
		conn, _ := b.currentConnection()
		select {
		case <-b.stopping:
			return
		case <-conn.NotifyClose(make(chan *amqp.Error, 1)):
		}
		recovered := b.reconnect(brokerReconnectTimeout, amqp.Dial)
		if !recovered {
			return
		}
	}
}

func (b *Broker) startRecoveryLocked(timeout time.Duration) bool {
	select {
	case <-b.stopping:
		return false
	default:
	}
	b.connected = false
	if b.retryTimer == nil {
		// A 504 can precede NotifyClose. Both share one deadline, even if AMQP blocks.
		b.retryTimer = time.AfterFunc(timeout, func() {
			select {
			case <-b.stopping:
			default:
				log.Fatalf("[PORTHOS] Broker reconnection timed out after %s; exiting", timeout)
			}
		})
		log.Printf("[PORTHOS] Broker connection lost; reconnecting for up to %s", timeout)
	}
	return true
}

func (b *Broker) reconnect(timeout time.Duration, dial func(string) (*amqp.Connection, error)) bool {
	b.m.Lock()
	active := b.startRecoveryLocked(timeout)
	b.m.Unlock()
	if !active {
		return false
	}

	for {
		select {
		case <-b.stopping:
			return false
		default:
		}
		conn, err := dial(b.url)
		if err == nil {
			b.m.Lock()
			if b.retryTimer == nil || !b.retryTimer.Stop() {
				b.m.Unlock()
				conn.Close()
				return false
			}
			b.retryTimer = nil
			b.connection = conn
			b.connected = true
			receivers := b.reestablishs
			b.m.Unlock()

			log.Print("[PORTHOS] Connection reestablished")
			for _, c := range receivers {
				select {
				case c <- true:
				default:
					// An unread notification must not block monitoring the next disconnect.
				}
			}
			return true
		}

		select {
		case <-b.stopping:
			return false
		case <-time.After(b.config.ReconnectInterval):
		}
	}
}
