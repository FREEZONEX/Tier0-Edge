package dataingest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"backend/internal/infra/loglimit"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
)

const (
	mqttConnectTimeout = 5 * time.Second
	mqttRetryInterval  = 3 * time.Second
	mqttStartupTries   = 5
)

var (
	mqttConnectErrorLog   = loglimit.New("dataingest.mqtt_connect")
	mqttConnectionLostLog = loglimit.New("dataingest.mqtt_connection_lost")
	mqttSubscribeErrorLog = loglimit.New("dataingest.mqtt_subscribe")
)

func (s *Service) mqttClientOptions() (*mqtt.ClientOptions, error) {
	opts := mqtt.NewClientOptions()
	for _, broker := range splitBrokers(s.cfg.MqttBrokers) {
		opts.AddBroker(broker)
	}
	if len(opts.Servers) == 0 {
		return nil, errors.New("dataingest mqtt brokers is empty")
	}
	opts.SetUsername(s.cfg.MqttUsername)
	opts.SetPassword(s.cfg.MqttPassword)
	opts.SetConnectRetry(false)
	opts.SetAutoReconnect(false)
	opts.SetConnectTimeout(mqttConnectTimeout)
	opts.SetWriteTimeout(mqttConnectTimeout)
	return opts, nil
}

func (s *Service) publishMQTTOnce(ctx context.Context, topic string, qos byte, retain bool, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	opts, err := s.mqttClientOptions()
	if err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		timeout := min(mqttConnectTimeout, time.Until(deadline))
		if timeout <= 0 {
			return context.DeadlineExceeded
		}
		opts.SetConnectTimeout(timeout)
	}
	// OpenAPI v1 can broadcast without a standing subscription or persistent session.
	client := mqtt.NewClient(opts.SetClientID("tier0-openapi-write-" + uuid.NewString()).SetCleanSession(true))
	defer client.Disconnect(100)
	// Paho cannot cancel an in-flight Connect, including broker failover. Wait
	// for it to settle so it cannot open a socket after this write has returned.
	if err, _ := waitMQTTConnect(ctx, client.Connect(), true); err != nil {
		return fmt.Errorf("mqtt publish connection failed: %w", err)
	}
	return publishMQTT(ctx, client, topic, qos, retain, payload)
}

func publishMQTT(ctx context.Context, client mqtt.Client, topic string, qos byte, retain bool, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := waitMQTTWrite(ctx, client.Publish(topic, qos, retain, payload)); err != nil {
		return fmt.Errorf("mqtt publish failed for topic %s: %w", topic, err)
	}
	return nil
}

func waitMQTTWrite(ctx context.Context, token mqtt.Token) error {
	ctx, cancel := context.WithTimeout(ctx, mqttConnectTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-token.Done():
		return token.Error()
	}
}

func (s *Service) runMQTT(ctx context.Context, client mqtt.Client, options *mqtt.ClientOptions, lost <-chan error, initial chan<- error, done chan<- struct{}) {
	defer close(done)
	defer func() { client.Disconnect(500) }()
	backgroundMQTT := initial == nil

	topics := splitTopics(s.cfg.MqttTopic)
	if len(topics) == 0 {
		topics = []string{"#"}
	}
	connectFailures := 0
	for ctx.Err() == nil {
		attemptedAt := time.Now()
		attemptCtx, cancelAttempt := ctx, func() {}
		if initial != nil {
			attemptCtx, cancelAttempt = context.WithTimeout(ctx, mqttConnectTimeout)
		}
		// After synchronous startup, allow Paho to try every broker in the
		// list. Its connect timeout applies to each address, not the list.
		err, completed := waitMQTTConnect(attemptCtx, client.Connect(), backgroundMQTT)
		cancelAttempt()
		if ctx.Err() != nil {
			return
		}
		if !completed {
			// A legacy transport can outlive the connect timeout (for example,
			// a TLS handshake through a proxy). Keep the prior bounded return
			// and detach the timed-out attempt before creating another client.
			client.Disconnect(0)
			client = mqtt.NewClient(options)
			s.mu.Lock()
			if !s.closed {
				s.client = client
			}
			s.mu.Unlock()
		}
		if err != nil {
			mqttConnectErrorLog.Errorf(ctx, "dataingest mqtt connect failed: %v", err)
			s.reportMQTTConnector(ConnectorStateLost, "mqttConnectFailed")
			if initial != nil {
				connectFailures++
				// Preserve the synchronous startup window even when MQTT
				// refuses an attempt before the old five-second wait expired.
				delay := max(0, time.Until(attemptedAt.Add(mqttConnectTimeout)))
				if connectFailures < mqttStartupTries {
					delay += mqttConnectTimeout / time.Duration(mqttStartupTries+1-connectFailures)
				}
				if !waitMQTTRetry(ctx, delay) {
					return
				}
				if connectFailures == mqttStartupTries {
					initial <- err
					return
				}
				continue
			}
		} else {
			s.runMQTTSubscription(ctx, client, topics, lost, initial)
			initial = nil
		}
		if !waitMQTTRetry(ctx, mqttRetryInterval) {
			return
		}
	}
}

func waitMQTTConnect(ctx context.Context, token mqtt.Token, backgroundMQTT bool) (err error, completed bool) {
	if backgroundMQTT {
		// Wait for the configured K3s TCP attempt so shutdown cannot return
		// while the attempt could still open a socket.
		<-token.Done()
		return token.Error(), true
	}
	select {
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return errors.New("connect mqtt timeout"), false
		}
		return ctx.Err(), false
	case <-token.Done():
		return token.Error(), true
	}
}

func (s *Service) runMQTTSubscription(ctx context.Context, client mqtt.Client, topics []string, lost <-chan error, initial chan<- error) {
	for ctx.Err() == nil {
		err := s.subscribeMQTTTopics(ctx, client, topics)
		if ctx.Err() != nil {
			return
		}
		connected := client.IsConnectionOpen()
		switch {
		case !connected:
			s.reportMQTTConnector(ConnectorStateLost, "mqttConnectionLost")
		case err == nil:
			s.reportMQTTConnector(ConnectorStateConnected, "")
		default:
			mqttSubscribeErrorLog.Errorf(ctx, "dataingest mqtt subscribe failed, retrying: %v", err)
			s.reportMQTTConnector(ConnectorStateLost, "mqttSubscribeFailed")
		}
		if initial != nil {
			// Legacy startup requires a connection. A refused subscription is
			// retried after the Backend HTTP authorization route is available.
			initial <- nil
			initial = nil
		}
		if !connected {
			return
		}
		if err == nil {
			for client.IsConnectionOpen() {
				select {
				case <-ctx.Done():
					return
				case err := <-lost:
					mqttConnectionLostLog.Errorf(ctx, "dataingest mqtt connection lost: %v", err)
				}
			}
			s.reportMQTTConnector(ConnectorStateLost, "mqttConnectionLost")
			return
		}
		if !waitMQTTRetry(ctx, mqttRetryInterval) {
			return
		}
	}
}

func (s *Service) subscribeMQTTTopics(ctx context.Context, client mqtt.Client, topics []string) error {
	for _, topic := range topics {
		if err := ctx.Err(); err != nil {
			return err
		}
		token := client.Subscribe(topic, 1, func(_ mqtt.Client, msg mqtt.Message) {
			s.consumeMQTT(ctx, msg)
		})
		timeout := time.NewTimer(10 * time.Second)
		select {
		case <-ctx.Done():
			timeout.Stop()
			return ctx.Err()
		case <-timeout.C:
			return fmt.Errorf("subscribe mqtt %s timeout", topic)
		case <-token.Done():
			timeout.Stop()
		}
		if err := token.Error(); err != nil {
			return fmt.Errorf("subscribe mqtt %s: %w", topic, err)
		}
		subscribeToken, ok := token.(*mqtt.SubscribeToken)
		if !ok {
			return fmt.Errorf("subscribe mqtt %s: unexpected token type %T", topic, token)
		}
		if err := validateMQTTSubscribeResult(topic, subscribeToken.Result()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) consumeMQTT(ctx context.Context, msg mqtt.Message) {
	s.mu.Lock()
	if s.closed || ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.mqttInFlight.Add(1)
	s.mu.Unlock()
	defer s.mqttInFlight.Done()

	_ = s.Consume(ctx, msg.Topic(), msg.Payload())
}

func validateMQTTSubscribeResult(topic string, result map[string]byte) error {
	grantedQoS, ok := result[topic]
	if !ok {
		return fmt.Errorf("subscribe mqtt %s: missing SUBACK result", topic)
	}
	if grantedQoS > 2 {
		return fmt.Errorf("subscribe mqtt %s rejected by broker: code=0x%02x", topic, grantedQoS)
	}
	return nil
}

func waitMQTTRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
