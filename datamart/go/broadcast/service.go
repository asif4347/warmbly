package datamartbroadcast

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/warmbly/warmbly/internal/app/unsublink"
	"github.com/warmbly/warmbly/internal/errx"
	"github.com/warmbly/warmbly/internal/infrastructure/db"
	"github.com/warmbly/warmbly/internal/observability/errs"
)

// Service owns broadcasts: their domains, their recipients and the sender.
type Service struct {
	cfg   Config
	db    *db.DB
	ses   provider
	links *unsublink.Signer
	txt   txtLookup

	mu       sync.Mutex
	account  accountState
	accounts time.Time // when account was read
	holdAll  time.Time // no sends before this, after SES said to slow down
	history  map[string]history
}

type history struct {
	at       time.Time
	dailyCap int
}

// New builds the service and its tables. It returns nil when the feature is
// off, so callers treat a nil service as "not available here".
func New(ctx context.Context, cfg Config, database *db.DB, links *unsublink.Signer) (*Service, error) {
	if !cfg.Ready() || database == nil {
		return nil, nil
	}
	p, err := newSESProvider(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s := &Service{cfg: cfg, db: database, ses: p, links: links, txt: lookupTXT, history: map[string]history{}}
	if err := s.migrate(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Run sends due broadcasts and rechecks domains until ctx ends.
func (s *Service) Run(ctx context.Context) {
	log.Info().Str("region", s.cfg.Region).Bool("local", s.cfg.Local()).Msg("datamart broadcasts: running")
	go s.every(ctx, verifyEvery, "domain checks", s.checkDueDomains)
	s.every(ctx, tickEvery, "sender", s.tick)
}

func (s *Service) every(ctx context.Context, d time.Duration, what string, fn func(context.Context) error) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.guarded(ctx, fn); err != nil && ctx.Err() == nil {
			log.Error().Err(err).Str("job", what).Msg("datamart broadcasts: job failed")
			errs.CaptureException(err)
			select { // a broken database must not be hammered every second
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
		}
	}
}

// guarded keeps one bad broadcast from taking the backend down.
func (s *Service) guarded(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Interface("panic", r).Msg("datamart broadcasts: recovered")
			err = errPanic
		}
	}()
	return fn(ctx)
}

// Available is the switch the dashboard reads for a workspace.
func (s *Service) Available(orgID uuid.UUID) bool {
	return s != nil && s.cfg.Allows(orgID)
}

var errPanic = errors.New("recovered from a panic")

var errOff = errx.NewWithIdentifier(errx.NotFound, "broadcasts_unavailable", "Broadcasts are not switched on for this workspace. Ask the Datamart team to turn them on.")

func notFound(what string) *errx.Error { return errx.New(errx.NotFound, what+" not found") }

func bad(msg string) *errx.Error { return errx.New(errx.BadRequest, msg) }

func conflict(msg string) *errx.Error { return errx.New(errx.Conflict, msg) }

func internal(err error) *errx.Error {
	log.Error().Err(err).Msg("datamart broadcasts")
	errs.CaptureException(err)
	return errx.InternalError()
}
