package alerting

import (
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"time"
)

// Alerts leave through the outbox: one queue per destination (each webhook
// address, and the mail server), sent in order by one goroutine that lives
// while its queue is not empty. A destination that does not answer therefore
// holds up neither the work that raised the alert nor any other destination.
//
// Nothing is dropped silently: a delivery that fails is tried three times, and
// one that is given up (all attempts failed, the queue is full, or Janus stops
// first) is logged as an error and counted in janus_alert_dispatch_total. The
// in-app notification is written before any of this.

const (
	// outboxLimit bounds the deliveries waiting for one destination.
	outboxLimit = 1000
	// deliveryAttempts is the first try plus two retries.
	deliveryAttempts = 3
)

// retryDelay is the wait before the second and the third attempt.
var retryDelay = []time.Duration{2 * time.Second, 10 * time.Second}

type delivery struct {
	ctx     context.Context // the caller's values, without its cancellation
	channel string
	title   string
	// send makes one attempt. It reports whether another one could help.
	send func(ctx context.Context) (retry bool, err error)
}

type outbox struct {
	mu     sync.Mutex
	queues map[string][]delivery
	wg     sync.WaitGroup
	// stop is closed when shutdown runs out of time.
	stopOnce sync.Once
	stopInit sync.Once
	stop     chan struct{}
}

func (o *outbox) stopped() chan struct{} {
	o.stopInit.Do(func() { o.stop = make(chan struct{}) })
	return o.stop
}

func (d *Dispatcher) enqueue(destination string, job delivery) {
	o := &d.outbox
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.queues == nil {
		o.queues = map[string][]delivery{}
	}
	waiting, running := o.queues[destination]
	if len(waiting) >= outboxLimit {
		d.gaveUp(job, errors.New("too many alerts are already waiting for this destination"))
		return
	}
	o.queues[destination] = append(waiting, job)
	if !running {
		o.wg.Add(1)
		go d.deliverQueue(destination)
	}
}

func (d *Dispatcher) deliverQueue(destination string) {
	o := &d.outbox
	defer o.wg.Done()
	for {
		o.mu.Lock()
		waiting := o.queues[destination]
		if len(waiting) == 0 {
			delete(o.queues, destination)
			o.mu.Unlock()
			return
		}
		job := waiting[0]
		o.queues[destination] = waiting[1:]
		o.mu.Unlock()
		d.deliver(job)
	}
}

func (d *Dispatcher) deliver(job delivery) {
	stop := d.outbox.stopped()
	ctx, cancel := context.WithCancel(job.ctx)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			//lint:ignore ST1005 the text starts with the product name
			d.gaveUp(job, errors.New("Janus stopped before it could be delivered"))
			return
		}
		retry, err := job.send(ctx)
		if err == nil {
			d.metrics.AlertDispatch.WithLabelValues(job.channel, "ok").Inc()
			return
		}
		if !retry || attempt == deliveryAttempts {
			d.gaveUp(job, err)
			return
		}
		d.logger.WarnContext(job.ctx, "alert delivery failed; trying again", "channel", job.channel, "title", job.title, "attempt", attempt, "error", err.Error())
		select {
		case <-ctx.Done():
		case <-time.After(retryDelay[attempt-1]):
		}
	}
}

func (d *Dispatcher) gaveUp(job delivery, err error) {
	d.logger.ErrorContext(job.ctx, "deliver "+job.channel+" alert", "title", job.title, "error", err.Error())
	d.metrics.AlertDispatch.WithLabelValues(job.channel, "error").Inc()
}

// Drain waits until every queued webhook and email has been delivered or given
// up. When ctx ends first the rest is given up, each with an error in the log.
// main calls it at shutdown, after everything that raises alerts has stopped.
func (d *Dispatcher) Drain(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		d.outbox.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	d.outbox.stopOnce.Do(func() { close(d.outbox.stopped()) })
	<-done
}

func (d *Dispatcher) queueWebhook(ctx context.Context, url string, ev Event) {
	d.enqueue("webhook "+url, delivery{
		ctx: context.WithoutCancel(ctx), channel: "webhook", title: ev.Title,
		send: func(ctx context.Context) (bool, error) {
			err := d.postWebhook(ctx, url, ev)
			var refused *webhookStatusError
			if errors.As(err, &refused) {
				// 4xx: the same request will be refused again.
				return refused.status >= 500 || refused.status == 408 || refused.status == 429, err
			}
			return url != "", err
		},
	})
}

// queueEmail sends every recipient a message of their own: one refused address
// costs nobody else the alert, and nobody sees the others' addresses.
func (d *Dispatcher) queueEmail(ctx context.Context, recipients map[string]bool, ev Event) {
	if !d.smtp.Configured() {
		return
	}
	addresses := []string{}
	for id := range recipients {
		u, err := d.store.UserByID(ctx, id)
		if err != nil {
			d.gaveUp(delivery{ctx: ctx, channel: "email", title: ev.Title}, fmt.Errorf("look up recipient %s: %w", id, err))
			continue
		}
		if strings.Contains(u.Email, "@") {
			addresses = append(addresses, u.Email)
		}
	}
	slices.Sort(addresses)
	for _, to := range slices.Compact(addresses) {
		msg := alertMessage(d.smtp.From, []string{to}, ev, time.Now())
		d.enqueue("email", delivery{
			ctx: context.WithoutCancel(ctx), channel: "email", title: ev.Title,
			send: func(ctx context.Context) (bool, error) {
				// The mail client takes no context: at shutdown the
				// conversation is left behind instead of waited for.
				sent := make(chan error, 1)
				go func() { sent <- SendMail(d.smtp, []string{to}, msg) }()
				var err error
				select {
				case err = <-sent:
				case <-ctx.Done():
					return true, ctx.Err()
				}
				if err == nil {
					return false, nil
				}
				var reply *textproto.Error
				refused := errors.As(err, &reply) && reply.Code >= 500 // for good
				return !refused, fmt.Errorf("to %s: %w", to, err)
			},
		})
	}
}
