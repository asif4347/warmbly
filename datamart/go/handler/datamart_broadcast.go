package handler

// Datamart Warmup: the broadcasts API (datamart/go/broadcast). Copied into
// internal/api/handler by datamart/rebrand.py, which also adds the one-line
// hooks in routes.go, main.go and unsubscribe.go. Not part of Warmbly.

import (
	"context"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/warmbly/warmbly/internal/api/middleware"
	"github.com/warmbly/warmbly/internal/app/datamartbroadcast"
	"github.com/warmbly/warmbly/internal/app/unsublink"
	"github.com/warmbly/warmbly/internal/errx"
	"github.com/warmbly/warmbly/internal/infrastructure/db"
	"github.com/warmbly/warmbly/internal/models"
)

// datamartBroadcasts is nil when the feature is off on this server.
var datamartBroadcasts *datamartbroadcast.Service

// StartDatamartBroadcasts builds the service and starts its sender. A failure
// leaves broadcasts off and the rest of the app running.
func StartDatamartBroadcasts(ctx context.Context, h *Handler, database *db.DB) {
	svc, err := datamartbroadcast.New(ctx, datamartbroadcast.ConfigFromEnv(), database, h.UnsubscribeLinks)
	if err != nil {
		log.Error().Err(err).Msg("datamart broadcasts: off, could not start")
		return
	}
	if svc == nil {
		return
	}
	datamartBroadcasts = svc
	go svc.Run(ctx)
}

// DatamartPublicRoutes takes SES's delivery events. Unauthenticated: each one
// is checked against Amazon's signature and our own topic.
func (h *Handler) DatamartPublicRoutes(r *gin.Engine) {
	r.POST("/datamart/ses-events", func(c *gin.Context) {
		if datamartBroadcasts == nil {
			c.Status(http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 512<<10))
		if err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		switch err := datamartBroadcasts.HandleEvent(c.Request.Context(), body); {
		case err == nil:
			c.Status(http.StatusOK)
		case datamartbroadcast.IsBadEvent(err):
			log.Warn().Err(err).Msg("datamart broadcasts: refused an event")
			c.Status(http.StatusForbidden)
		default:
			log.Error().Err(err).Msg("datamart broadcasts: event failed, SNS will retry")
			c.Status(http.StatusInternalServerError)
		}
	})
}

// DatamartRoutes mounts the dashboard's side. Reading needs the campaigns
// view, writing drafts the campaigns write, and sending the send permission,
// the same three gates campaigns use; domains need the mailbox permission.
func (h *Handler) DatamartRoutes(g *gin.RouterGroup, m *middleware.Handler) {
	b := g.Group("/datamart")
	b.Use(m.RequireOrganization())
	read, write, bulk := m.RateLimitMiddleware(models.RateLimitRead), m.RateLimitMiddleware(models.RateLimitWrite), m.RateLimitMiddleware(models.RateLimitBulk)
	view := m.RequireAccess(models.PermViewCampaigns, models.APIPermReadCampaigns)
	edit := m.RequireAccess(models.PermManageCampaigns, models.APIPermWriteCampaigns)
	send := m.RequireAccess(models.PermSendCampaigns, models.APIPermSendCampaigns)
	domains := m.RequireAccess(models.PermManageEmails, models.APIPermWriteEmails)

	b.GET("/broadcasts/status", read, view, func(c *gin.Context) {
		org := middleware.GetOrganizationID(c)
		c.JSON(http.StatusOK, gin.H{"available": org != nil && datamartBroadcasts.Available(*org)})
	})
	b.GET("/broadcast-domains", read, view, datamartOrg(func(c *gin.Context, org uuid.UUID) (any, *errx.Error) {
		return datamartList(datamartBroadcasts.ListDomains(c.Request.Context(), org))
	}))
	b.POST("/broadcast-domains", write, domains, datamartUser(func(c *gin.Context, org, user uuid.UUID) (any, *errx.Error) {
		var in struct {
			Domain string `json:"domain"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			return nil, errx.InvalidBody(err)
		}
		d, xerr := datamartBroadcasts.AddDomain(c.Request.Context(), org, user, in.Domain)
		if xerr == nil {
			h.datamartAudit(c, models.AuditActionCreate, d.ID, "broadcast domain added", d.Domain)
		}
		return d, xerr
	}))
	b.POST("/broadcast-domains/:id/check", write, domains, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		return datamartBroadcasts.CheckDomain(c.Request.Context(), org, id)
	}))
	b.POST("/broadcast-domains/:id/resume", write, domains, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		d, xerr := datamartBroadcasts.ResumeDomain(c.Request.Context(), org, id)
		if xerr == nil {
			h.datamartAudit(c, models.AuditActionUpdate, id, "broadcast domain resumed after an automatic stop", d.Domain)
		}
		return d, xerr
	}))
	b.DELETE("/broadcast-domains/:id", write, domains, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		xerr := datamartBroadcasts.RemoveDomain(c.Request.Context(), org, id)
		if xerr == nil {
			h.datamartAudit(c, models.AuditActionDelete, id, "broadcast domain removed", "")
		}
		return gin.H{"ok": true}, xerr
	}))

	b.GET("/broadcasts", read, view, datamartOrg(func(c *gin.Context, org uuid.UUID) (any, *errx.Error) {
		return datamartList(datamartBroadcasts.List(c.Request.Context(), org))
	}))
	b.POST("/broadcasts", write, edit, datamartUser(func(c *gin.Context, org, user uuid.UUID) (any, *errx.Error) {
		var in struct {
			Name string `json:"name"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			return nil, errx.InvalidBody(err)
		}
		return datamartBroadcasts.Create(c.Request.Context(), org, user, in.Name)
	}))
	b.GET("/broadcasts/:id", read, view, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		return datamartBroadcasts.Get(c.Request.Context(), org, id)
	}))
	b.PATCH("/broadcasts/:id", write, edit, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		var in datamartbroadcast.Write
		if err := c.ShouldBindJSON(&in); err != nil {
			return nil, errx.InvalidBody(err)
		}
		return datamartBroadcasts.Update(c.Request.Context(), org, id, &in)
	}))
	b.DELETE("/broadcasts/:id", write, edit, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		return gin.H{"ok": true}, datamartBroadcasts.Delete(c.Request.Context(), org, id)
	}))
	b.GET("/broadcasts/:id/audience", bulk, view, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		return datamartBroadcasts.Audience(c.Request.Context(), org, id)
	}))
	b.GET("/broadcasts/:id/recipients", read, view, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
		after := 0
		if v := c.Query("cursor"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return nil, errx.New(errx.BadRequest, "invalid cursor")
			}
			after = n
		}
		rows, next, xerr := datamartBroadcasts.Recipients(c.Request.Context(), org, id, c.DefaultQuery("filter", "sent"), after)
		return gin.H{"data": rows, "pagination": gin.H{"next_cursor": datamartCursor(next), "has_more": next > 0}}, xerr
	}))
	b.POST("/broadcasts/:id/test", bulk, send, datamartUser(func(c *gin.Context, org, user uuid.UUID) (any, *errx.Error) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			return nil, errx.New(errx.BadRequest, "invalid id")
		}
		u, xerr := h.UserService.GetUser(c.Request.Context(), user)
		if xerr != nil {
			return nil, xerr
		}
		return gin.H{"sent_to": u.Email}, datamartBroadcasts.SendTest(c.Request.Context(), org, id, u.Email)
	}))
	b.POST("/broadcasts/:id/start", write, send, datamartUser(func(c *gin.Context, org, user uuid.UUID) (any, *errx.Error) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			return nil, errx.New(errx.BadRequest, "invalid id")
		}
		var in datamartbroadcast.Start
		if err := c.ShouldBindJSON(&in); err != nil {
			return nil, errx.InvalidBody(err)
		}
		b, xerr := datamartBroadcasts.StartNow(c.Request.Context(), org, user, id, &in)
		if xerr == nil {
			h.datamartAudit(c, models.AuditActionUpdate, id, "broadcast "+b.Status, b.Name)
		}
		return b, xerr
	}))
	for _, action := range []string{"pause", "resume", "cancel", "unschedule"} {
		b.POST("/broadcasts/:id/"+action, write, send, datamartID(func(c *gin.Context, org, id uuid.UUID) (any, *errx.Error) {
			b, xerr := datamartBroadcasts.SetStatus(c.Request.Context(), org, id, action)
			if xerr == nil {
				h.datamartAudit(c, models.AuditActionUpdate, id, "broadcast "+action, b.Name)
			}
			return b, xerr
		}))
	}
}

func datamartCursor(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func datamartList[T any](list []T, xerr *errx.Error) (any, *errx.Error) {
	return gin.H{"data": list}, xerr
}

func datamartAnswer(c *gin.Context, out any, xerr *errx.Error) {
	if xerr != nil {
		errx.JSON(c, xerr)
		return
	}
	c.JSON(http.StatusOK, out)
}

func datamartOrg(fn func(*gin.Context, uuid.UUID) (any, *errx.Error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		org := middleware.GetOrganizationID(c)
		if org == nil {
			errx.JSON(c, errx.New(errx.BadRequest, "no organization selected"))
			return
		}
		out, xerr := fn(c, *org)
		datamartAnswer(c, out, xerr)
	}
}

func datamartID(fn func(*gin.Context, uuid.UUID, uuid.UUID) (any, *errx.Error)) gin.HandlerFunc {
	return datamartOrg(func(c *gin.Context, org uuid.UUID) (any, *errx.Error) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			return nil, errx.New(errx.BadRequest, "invalid id")
		}
		return fn(c, org, id)
	})
}

func datamartUser(fn func(*gin.Context, uuid.UUID, uuid.UUID) (any, *errx.Error)) gin.HandlerFunc {
	return datamartOrg(func(c *gin.Context, org uuid.UUID) (any, *errx.Error) {
		user, err := middleware.GetUserUUID(c)
		if err != nil {
			return nil, errx.New(errx.Unauthorized, "sign in again")
		}
		return fn(c, org, user)
	})
}

// datamartAudit logs under the campaign entity, so teammates' views refresh
// and the entry reads next to the other sending actions.
func (h *Handler) datamartAudit(c *gin.Context, action models.AuditAction, id uuid.UUID, what, name string) {
	h.auditOrg(c, action, models.AuditEntityCampaign, &id, nil, map[string]string{"source": what, "name": name})
}

// datamartUnsubscribe sends a broadcast's opt-out to the broadcasts service
// and everything else down the usual path.
func (h *Handler) datamartUnsubscribe(ctx context.Context, claims unsublink.Claims, via string) *errx.Error {
	if ours, xerr := datamartBroadcasts.Unsubscribe(ctx, claims.OrgID, claims.CampaignID, claims.ContactID, via); ours {
		return xerr
	}
	return h.AdvancedService.UnsubscribeFromLink(ctx, claims.OrgID, claims.CampaignID, claims.ContactID, via)
}
