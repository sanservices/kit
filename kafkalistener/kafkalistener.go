package kafkalistener

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"os"
	"time"

	"github.com/IBM/sarama"
	"github.com/ThreeDotsLabs/watermill"
	"github.com/ThreeDotsLabs/watermill-kafka/v3/pkg/kafka"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/hamba/avro/v2"
	"github.com/hamba/avro/v2/registry"
	tlskit "github.com/sanservices/kit/tls"
)

var ErrBrokerNotEnabled error = errors.New("message broker is not enabled")
var ErrPublishOnConsumeOnly error = errors.New("message broker was set as a consume only")

func New(
	ctx context.Context,
	config *KafkaConfig,
	debug bool,
) (*MessageBroker, error) {

	log.Println("Creating message broker...")
	if !config.Enabled {
		return &MessageBroker{enabled: false}, nil
	}

	// Log sarama internals (connection errors, producer retries and the error behind each one).
	sarama.Logger = log.New(os.Stdout, "[sarama] ", log.LstdFlags)

	var publisher *kafka.Publisher

	tlsConfig, err := tlskit.GetTLSConf(config.TLS)
	if err != nil {
		log.Println("Error getting TLS configuration: ", err)
		return nil, err
	}

	saramaConfig := setSaramaConfig(config, tlsConfig)
	watermillLogger := watermill.NewStdLoggerWithOut(os.Stdout, debug, debug)

	publisher, err = configurePublisher(config, saramaConfig, watermillLogger)
	if err != nil {
		log.Println("Error creating publisher: ", err)
		return nil, err
	}

	registryClient, err := GetRegistryClient(tlsConfig, config.SchemaReg)
	if err != nil {
		log.Println("Error creating registry client: ", err)
		return nil, err
	}

	subscriberConfig := kafka.SubscriberConfig{
		Brokers:               config.Brokers,
		Unmarshaler:           kafka.DefaultMarshaler{},
		OverwriteSaramaConfig: saramaConfig,
		ConsumerGroup:         config.ConsumerGroupID,
		NackResendSleep:       time.Second * 60,
		ReconnectRetrySleep:   time.Second * 60,
	}

	routerConfig := message.RouterConfig{CloseTimeout: 20 * time.Second}
	router, err := message.NewRouter(routerConfig, watermillLogger)
	if err != nil {
		log.Println("Error creating router: ", err)
		return nil, err
	}

	return &MessageBroker{
		enabled:          true,
		subscriberConfig: subscriberConfig,
		publisher:        publisher,
		registryClient:   registryClient,
		logger:           watermillLogger,
		router:           router,
	}, nil
}

// SetSchema Gets the schema from the schema-registry,
//
// if it doesn't exists tries to register the schema.
func (mb *MessageBroker) SetSchema(topic *Topic) error {
	if !mb.enabled {
		return ErrBrokerNotEnabled
	}

	ctx := context.Background()
	subject := topic.Name + "-value"
	var err error
	var schemaInfo registry.SchemaInfo
	var schemaID int

	// if the topic wont register the definition,
	// just grab the schema from the registry.
	if !topic.RegisterSchema {
		topic.Schema, err = mb.registryClient.GetLatestSchema(ctx, subject)
		return err
	}

	// return schema if it exists in the registry with the given avro definition.
	schemaID, topic.Schema, _ = mb.registryClient.IsRegistered(ctx, subject, topic.RawSchema)
	if schemaID > 0 {
		return nil
	}

	// Get the most recent schema from the registry.
	schemaInfo, err = mb.registryClient.GetLatestSchemaInfo(ctx, subject)
	if err == nil && (schemaInfo.Version >= 0 && schemaInfo.Version >= topic.Version) {
		topic.Schema = schemaInfo.Schema
		return nil
	}

	// Attempt to register the schema in the registry.
	_, topic.Schema, err = mb.registryClient.CreateSchema(ctx, subject, topic.RawSchema)
	return err
}

func (mb *MessageBroker) Publish(topic *Topic, data interface{}) error {
	var payload []byte
	var id int
	var err error

	if !mb.enabled {
		return ErrBrokerNotEnabled
	}

	if mb.publisher == nil {
		return ErrPublishOnConsumeOnly
	}
	ctx := context.Background()
	schemaIdBytes := make([]byte, 4)

	compactSchema, err := compactSchema(topic.RawSchema)
	if err != nil {
		return err
	}

	id, _, err = mb.registryClient.IsRegistered(ctx, topic.Name+"-value", compactSchema)
	if err != nil {
		id, _, err = mb.registryClient.CreateSchema(ctx, topic.Name+"-value", compactSchema)
		if err != nil {
			return err
		}
	}

	binary.BigEndian.PutUint32(schemaIdBytes, uint32(id))

	messageToSend, err := avro.Marshal(topic.Schema, data)
	if err != nil {
		return err
	}

	payload = append(payload, byte(0))
	payload = append(payload, schemaIdBytes...) //Magic number
	payload = append(payload, messageToSend...)

	msg := message.NewMessage(watermill.NewUUID(), payload)
	if err := mb.publisher.Publish(topic.Name, msg); err != nil {
		log.Printf("Error publishing message %s to topic %s: %v", msg.UUID, topic.Name, err)
		return err
	}

	return nil
}

func GetRegistryClient(tlsConfig *tls.Config, schemaReg string) (*registry.Client, error) {
	httpsClient := tlskit.GetHTTPSClient(tlsConfig)

	return registry.NewClient(schemaReg, registry.WithHTTPClient(httpsClient))
}

func setSaramaConfig(config *KafkaConfig, tlsConfig *tls.Config) *sarama.Config {
	saramaConfig := kafka.DefaultSaramaSubscriberConfig()

	saramaConfig.Net.TLS.Config = tlsConfig
	saramaConfig.Net.TLS.Enable = true
	saramaConfig.Version = sarama.V4_1_0_0
	saramaConfig.Metadata.RefreshFrequency = time.Second * 30
	saramaConfig.Metadata.Timeout = time.Minute * 1

	if config.FromOldest {
		saramaConfig.Consumer.Offsets.Initial = sarama.OffsetOldest
	} else {
		saramaConfig.Consumer.Offsets.Initial = sarama.OffsetNewest
	}

	sessionTimeout := config.SessionTimeout
	if sessionTimeout == 0 {
		sessionTimeout = 45 * time.Second
	}
	saramaConfig.Consumer.Group.Session.Timeout = sessionTimeout
	saramaConfig.Consumer.Group.Heartbeat.Interval = sessionTimeout / 3

	// Producer tweaks
	saramaConfig.Producer.Return.Successes = true
	// Keep the full retry window (5 × 250ms) well below the client's 10s publish timeout.
	saramaConfig.Producer.Retry.Backoff = 250 * time.Millisecond
	saramaConfig.Producer.Retry.Max = 5
	saramaConfig.Net.DialTimeout = 5 * time.Second
	saramaConfig.Net.WriteTimeout = 5 * time.Second
	saramaConfig.Net.ReadTimeout = 8 * time.Second
	saramaConfig.Producer.RequiredAcks = sarama.WaitForAll
	saramaConfig.Net.MaxOpenRequests = 1
	saramaConfig.Producer.Idempotent = true

	// Fix 1: cap per-partition consumer channel buffer (default 256) to limit in-process message accumulation
	saramaConfig.ChannelBufferSize = 64

	// Fix 4: bound fetch sizes to prevent a single broker response from consuming hundreds of MB
	saramaConfig.Consumer.Fetch.Default = 1 * 1024 * 1024 // 1 MB per fetch request
	saramaConfig.Consumer.Fetch.Max = 10 * 1024 * 1024    // 10 MB hard cap per fetch request

	return saramaConfig
}

// Overwrites the amount off time the consumer waits between poll request.
func (mb *MessageBroker) SetConsumerMaxWaitTime(waitms int) {
	saramaConfig := mb.subscriberConfig.OverwriteSaramaConfig
	saramaConfig.Consumer.MaxWaitTime = time.Duration(waitms) * time.Millisecond

}

// Overwrites the minimum amount of message bytes.
func (mb *MessageBroker) SetConsumerMinBytes(bytes int32) {
	saramaConfig := mb.subscriberConfig.OverwriteSaramaConfig
	saramaConfig.Consumer.Fetch.Min = bytes
}

// SetChannelBufferSize overrides the per-partition Sarama channel buffer (default 64).
func (mb *MessageBroker) SetChannelBufferSize(size int) {
	mb.subscriberConfig.OverwriteSaramaConfig.ChannelBufferSize = size
}

// SetConsumerFetchDefault overrides the default fetch request size in bytes.
func (mb *MessageBroker) SetConsumerFetchDefault(bytes int32) {
	mb.subscriberConfig.OverwriteSaramaConfig.Consumer.Fetch.Default = bytes
}

// SetConsumerFetchMax overrides the maximum fetch request size in bytes.
func (mb *MessageBroker) SetConsumerFetchMax(bytes int32) {
	mb.subscriberConfig.OverwriteSaramaConfig.Consumer.Fetch.Max = bytes
}

func configurePublisher(
	config *KafkaConfig,
	saramaConfig *sarama.Config,
	logger watermill.LoggerAdapter,
) (*kafka.Publisher, error) {
	if config.ConsumeOnly {
		return nil, nil
	}

	publisherConfig := kafka.PublisherConfig{
		Brokers:               config.Brokers,
		Marshaler:             kafka.DefaultMarshaler{},
		OverwriteSaramaConfig: saramaConfig,
	}

	return kafka.NewPublisher(publisherConfig, logger)
}

func compactSchema(schema string) (string, error) {
	var err error
	var str string
	cmpSchema := &bytes.Buffer{}
	err = json.Compact(cmpSchema, []byte(schema))
	if err != nil {
		return "", err
	}
	str = cmpSchema.String()
	return str, nil
}
