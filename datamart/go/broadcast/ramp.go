package datamartbroadcast

import "fmt"

// Health is what a domain's recent sends came to, over the last seven days or
// since the last time someone resumed it.
type Health struct {
	Sent       int `json:"sent"`
	Bounced    int `json:"bounced"`
	Complained int `json:"complained"`
}

func (h Health) bounceRate() float64    { return rate(h.Bounced, h.Sent) }
func (h Health) complaintRate() float64 { return rate(h.Complained, h.Sent) }

func rate(n, of int) float64 {
	if of <= 0 {
		return 0
	}
	return float64(n) / float64(of)
}

// Stops sit well under where SES acts (5% bounces puts an account under
// review) and where Gmail does (0.3% spam reports). A handful of bad results
// in a tiny sample is noise, so each needs a minimum count too.
const (
	stopBounceRate     = 0.02
	stopBounceCount    = 5
	stopComplaintRate  = 0.001
	stopComplaintCount = 2

	holdBounceRate    = 0.01
	holdComplaintRate = 0.0005
)

// stopReason says why a domain must stop sending, or "".
func (h Health) stopReason() string {
	if h.Complained >= stopComplaintCount && h.complaintRate() > stopComplaintRate {
		return fmt.Sprintf("%d of the last %d people marked these emails as spam. Sending stopped to protect your domain.", h.Complained, h.Sent)
	}
	if h.Bounced >= stopBounceCount && h.bounceRate() > stopBounceRate {
		return fmt.Sprintf("%d of the last %d emails bounced (%.1f%%). Sending stopped to protect your domain. Clean the list before you continue.", h.Bounced, h.Sent, h.bounceRate()*100)
	}
	return ""
}

// growing reports whether results are good enough to send more than before.
func (h Health) growing() bool {
	return h.bounceRate() <= holdBounceRate && h.complaintRate() <= holdComplaintRate
}

// dailyCap is how many emails a domain may send in a rolling 24 hours. A new
// domain starts at start, and each day may reach twice its best earlier day
// while results stay good; otherwise it holds at that best day.
func dailyCap(start, ceiling, best int, h Health) int {
	limit := best
	if h.growing() {
		limit = best * 2
	}
	return min(max(limit, start), max(ceiling, start))
}

// daysToSend estimates how many days a list takes from where a domain is now,
// if results stay good all the way.
func daysToSend(total, start, ceiling, best, usedToday int) int {
	days, today := 0, max(dailyCap(start, ceiling, best, Health{})-usedToday, 0)
	for left := total; left > 0 && days < 365; days++ {
		left -= today
		best = max(best, today)
		if days == 0 {
			best = max(best, today+usedToday)
		}
		today = dailyCap(start, ceiling, best, Health{})
	}
	return days
}
