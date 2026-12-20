package liria

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/authz"
	"github.com/liria24/bots/internal/platform/services"
	"github.com/liria24/bots/internal/platform/store"
	"golang.org/x/time/rate"
)

const defaultQueueCapacity = 512

var (
	ErrQueueFull        = errors.New("liria: notification queue is full")
	ErrDispatcherClosed = errors.New("liria: dispatcher shutting down")
)

// DeliveryClient abstracts Discord REST calls needed by Dispatcher for testing and production.
type DeliveryClient interface {
	CreateMessage(channelID snowflake.ID, messageCreate discord.MessageCreate, opts ...rest.RequestOpt) (*discord.Message, error)
	CreateDMChannel(userID snowflake.ID, opts ...rest.RequestOpt) (*discord.DMChannel, error)
	CreateWebhookMessage(webhookID snowflake.ID, webhookToken string, messageCreate discord.WebhookMessageCreate, params rest.CreateWebhookMessageParams, opts ...rest.RequestOpt) (*discord.Message, error)
}

// DeliveryJob represents a validated notification awaiting asynchronous Discord delivery.
type DeliveryJob struct {
	ID      string
	Profile services.ServiceProfile
	Payload NotificationPayload
}

// Dispatcher handles asynchronous route resolution, rate-limited Discord delivery,
// webhook persona delivery, and owner DM fallback without blocking HTTP callers.
type Dispatcher struct {
	store   *store.Store
	authz   *authz.Authorizer
	logger  *slog.Logger
	limiter *rate.Limiter

	clientMu sync.RWMutex
	client   DeliveryClient

	queue       chan DeliveryJob
	stateMu     sync.RWMutex
	closed      bool
	stopCh      chan struct{}
	stopOnce    sync.Once
	shutdownCtx context.Context
	wg          sync.WaitGroup
}

// NewDispatcher constructs an async notification dispatcher.
func NewDispatcher(st *store.Store, az *authz.Authorizer, logger *slog.Logger, capacity int) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	if capacity <= 0 {
		capacity = defaultQueueCapacity
	}
	return &Dispatcher{
		store:   st,
		authz:   az,
		logger:  logger,
		limiter: rate.NewLimiter(rate.Limit(20), 5),
		queue:   make(chan DeliveryJob, capacity),
		stopCh:  make(chan struct{}),
	}
}

// SetClient sets or updates the Discord DeliveryClient once the bot REST client is ready.
func (d *Dispatcher) SetClient(c DeliveryClient) {
	d.clientMu.Lock()
	d.client = c
	d.clientMu.Unlock()
}

func (d *Dispatcher) getClient() DeliveryClient {
	d.clientMu.RLock()
	c := d.client
	d.clientMu.RUnlock()
	return c
}

// Start runs the background delivery loop until ctx is cancelled or Shutdown is called,
// then drains remaining queued jobs.
func (d *Dispatcher) Start(ctx context.Context) {
	d.stateMu.Lock()
	d.closed = false
	d.stopCh = make(chan struct{})
	d.stopOnce = sync.Once{}
	d.shutdownCtx = nil
	stopCh := d.stopCh
	d.stateMu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			select {
			case <-ctx.Done():
				d.drainRemaining(d.getShutdownCtx())
				return
			case <-stopCh:
				d.drainRemaining(d.getShutdownCtx())
				return
			case job := <-d.queue:
				d.deliverWithTimeout(job, 15*time.Second)
			}
		}
	}()
}

// Shutdown marks the queue closed for new items, signals the worker loop to drain,
// and waits for in-flight/queued deliveries up to ctx.
func (d *Dispatcher) Shutdown(ctx context.Context) {
	d.stateMu.Lock()
	d.closed = true
	d.shutdownCtx = ctx
	if d.stopCh != nil {
		d.stopOnce.Do(func() {
			close(d.stopCh)
		})
	}
	d.stateMu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (d *Dispatcher) getShutdownCtx() context.Context {
	d.stateMu.RLock()
	ctx := d.shutdownCtx
	d.stateMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (d *Dispatcher) drainRemaining(parentCtx context.Context) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	drainCtx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()
	for {
		select {
		case job := <-d.queue:
			if drainCtx.Err() != nil {
				return
			}
			d.deliver(drainCtx, job)
		default:
			return
		}
	}
}

// Enqueue validates nothing further (expects normalized payload or validates here) and immediately
// queues the job for asynchronous delivery so HTTP /v1/notify can return 202 Accepted right away.
func (d *Dispatcher) Enqueue(profile services.ServiceProfile, payload NotificationPayload) (string, error) {
	norm, err := NormalizeAndValidatePayload(payload, profile)
	if err != nil {
		return "", err
	}
	job := DeliveryJob{
		ID:      newJobID(),
		Profile: profile,
		Payload: norm,
	}
	// Hold RLock across closed check and channel send so Shutdown never closes stopCh while a send wins after drain.
	d.stateMu.RLock()
	if d.closed {
		d.stateMu.RUnlock()
		return "", ErrDispatcherClosed
	}
	select {
	case d.queue <- job:
		d.stateMu.RUnlock()
		return job.ID, nil
	default:
		d.stateMu.RUnlock()
		return "", ErrQueueFull
	}
}

// EnqueueSystemAlert queues internal operational warnings (such as vrc-items silent selector breaks)
// for delivery to ("system", "alert") routes or Tier 1 Owner DMs.
func (d *Dispatcher) EnqueueSystemAlert(source, severity, title, body string) (string, error) {
	profile := services.ServiceProfile{
		ServiceID:   "system",
		DisplayName: "Liria System (" + source + ")",
		BrandColor:  0xEF4444,
	}
	return d.Enqueue(profile, NotificationPayload{
		Topic:    "alert",
		Severity: severity,
		Title:    title,
		Body:     body,
	})
}

func (d *Dispatcher) deliverWithTimeout(job DeliveryJob, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	d.deliver(ctx, job)
}

func (d *Dispatcher) deliver(ctx context.Context, job DeliveryJob) {
	client := d.getClient()
	if client == nil {
		d.logger.Warn("dropping notification: liria discord client not initialized",
			slog.String("job_id", job.ID),
			slog.String("service_id", job.Profile.ServiceID),
		)
		return
	}

	stamped := StampMessage(job.Profile, job.Payload)
	routes, err := d.store.ResolveNotificationRoutes(ctx, job.Profile.ServiceID, job.Payload.Topic)
	if err != nil {
		d.logger.Error("failed to resolve notification routes",
			slog.String("job_id", job.ID),
			slog.String("service_id", job.Profile.ServiceID),
			slog.String("topic", job.Payload.Topic),
			slog.Any("err", err),
		)
		return
	}

	if len(routes) == 0 {
		d.deliverOwnerDMs(ctx, client, job, stamped)
		return
	}

	for _, r := range routes {
		if err := d.limiter.Wait(ctx); err != nil {
			return
		}
		if r.WebhookID != "" && r.WebhookToken != "" {
			wid, wErr := snowflake.Parse(r.WebhookID)
			if wErr == nil {
				if _, err := client.CreateWebhookMessage(wid, r.WebhookToken, stamped.WebhookCreate, rest.CreateWebhookMessageParams{Wait: true}, rest.WithCtx(ctx)); err != nil {
					d.logger.Error("webhook notification delivery failed",
						slog.String("job_id", job.ID),
						slog.String("webhook_id", r.WebhookID),
						slog.Any("err", err),
					)
				}
				continue
			}
		}
		cid, cErr := snowflake.Parse(r.ChannelID)
		if cErr != nil {
			d.logger.Error("invalid channel id in route", slog.String("channel_id", r.ChannelID), slog.Any("err", cErr))
			continue
		}
		if _, err := client.CreateMessage(cid, stamped.MessageCreate, rest.WithCtx(ctx)); err != nil {
			d.logger.Error("channel notification delivery failed",
				slog.String("job_id", job.ID),
				slog.String("channel_id", r.ChannelID),
				slog.Any("err", err),
			)
		}
	}
}

func (d *Dispatcher) deliverOwnerDMs(ctx context.Context, client DeliveryClient, job DeliveryJob, stamped StampedMessage) {
	if d.authz == nil {
		return
	}
	owners := d.authz.OwnerIDs()
	if len(owners) == 0 {
		d.logger.Warn("no routes and no owner IDs for DM fallback", slog.String("job_id", job.ID))
		return
	}
	for _, ownerID := range owners {
		if err := d.limiter.Wait(ctx); err != nil {
			return
		}
		dm, err := client.CreateDMChannel(ownerID, rest.WithCtx(ctx))
		if err != nil {
			d.logger.Error("failed to open owner DM channel", slog.String("owner_id", ownerID.String()), slog.Any("err", err))
			continue
		}
		if _, err := client.CreateMessage(dm.ID(), stamped.MessageCreate, rest.WithCtx(ctx)); err != nil {
			d.logger.Error("failed to send owner DM fallback", slog.String("owner_id", ownerID.String()), slog.Any("err", err))
		}
	}
}

func newJobID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return "job_" + hex.EncodeToString(b[:])
}
