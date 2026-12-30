package datamartbroadcast

import (
	"html"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/warmbly/warmbly/internal/models"
	"github.com/warmbly/warmbly/internal/pkg/mailhtml"
	"github.com/warmbly/warmbly/internal/tasks"
)

var (
	anchorTag = regexp.MustCompile(`(?i)<a(\s)`)
	bodyOpen  = regexp.MustCompile(`(?i)<body[^>]*>`)
	bodyClose = regexp.MustCompile(`(?i)</body\s*>`)
)

// compose renders one person's copy. The footer is always ours: who sent it,
// where they are, and a working way out, whatever the author wrote above it.
func (s *Service) compose(b *Broadcast, domain string, recipientID uuid.UUID, to string, c models.Contact) outgoing {
	unsub := s.links.URL(b.orgID, b.ID, c.ID, time.Now())
	tc := tasks.TemplateContext{UnsubscribeLink: unsub}

	body := tasks.RenderHTMLTemplateWith(b.BodyHTML, c, tc)
	if !b.TrackClicks {
		body = anchorTag.ReplaceAllString(body, "<a ses:no-track$1")
	}
	pre := ""
	if p := oneLine(tasks.RenderTemplateWith(b.Preheader, c, tc)); p != "" {
		pre = `<div style="display:none;max-height:0;overflow:hidden;opacity:0;">` + html.EscapeString(p) + `</div>`
	}
	footer := `<div style="margin-top:32px;padding-top:16px;border-top:1px solid #e5e5e5;font:12px/1.6 Arial,sans-serif;color:#777777;">` +
		html.EscapeString(b.FromName) + `<br>` + html.EscapeString(b.FooterAddress) +
		`<br><a ses:no-track href="` + html.EscapeString(unsub) + `" style="color:#777777;text-decoration:underline;">Unsubscribe</a></div>`

	// A full HTML document keeps its own head and layout; anything else gets a
	// plain readable page around it.
	doc := body
	if open := bodyOpen.FindStringIndex(body); open != nil {
		doc = body[:open[1]] + pre + body[open[1]:]
		if end := bodyClose.FindAllStringIndex(doc, -1); len(end) > 0 {
			at := end[len(end)-1][0]
			doc = doc[:at] + footer + doc[at:]
		} else {
			doc += footer
		}
	} else {
		doc = `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"></head>` +
			`<body style="margin:0;padding:24px 16px;background:#ffffff;"><div style="max-width:600px;margin:0 auto;font:15px/1.6 Arial,sans-serif;color:#1a1a1a;">` +
			pre + body + footer + `</div></body></html>`
	}
	text := strings.TrimSpace(mailhtml.ToPlainText(body)) + "\n\n" + b.FromName + "\n" + b.FooterAddress + "\nUnsubscribe: " + unsub + "\n"

	return outgoing{
		OrgID:       b.orgID,
		RecipientID: recipientID,
		BroadcastID: b.ID,
		From:        mail.Address{Name: b.FromName, Address: b.FromLocal + "@" + domain},
		To:          to,
		ReplyTo:     b.ReplyTo,
		Subject:     oneLine(tasks.RenderTemplateWith(b.Subject, c, tc)),
		HTML:        doc,
		Text:        text,
		Unsubscribe: unsub,
	}
}
