package localverticals

import "time"

type ActivityFilter struct {
	Limit  int
	Cursor string
}
type InquiryPage struct {
	Items      []Inquiry `json:"items"`
	NextCursor string    `json:"next_cursor,omitempty"`
}
type VisitPage struct {
	Items      []Visit `json:"items"`
	NextCursor string  `json:"next_cursor,omitempty"`
}
type ActivityTransition struct {
	Status   string `json:"status"`
	Response string `json:"response,omitempty"`
}

func inquiryActions(actor Actor, owner string, value Inquiry, active bool) []string {
	result := []string{}
	if value.Status == "CLOSED" {
		return result
	}
	if actor.Subject == owner && active && value.Status == "OPEN" {
		result = append(result, "ANSWERED")
	}
	if actor.Subject == owner || actor.Subject == value.BuyerID {
		result = append(result, "CLOSED")
	}
	return result
}
func visitActions(actor Actor, owner string, value Visit, active bool, now time.Time) []string {
	result := []string{}
	if actor.Subject == owner && value.Status == "REQUESTED" && active && value.ScheduledAt.After(now) {
		result = append(result, "CONFIRMED", "DECLINED")
	}
	if value.Status == "REQUESTED" || value.Status == "CONFIRMED" {
		if actor.Subject == owner || actor.Subject == value.VisitorID {
			result = append(result, "CANCELLED")
		}
	}
	if actor.Subject == owner && value.Status == "CONFIRMED" && !value.ScheduledAt.After(now) {
		result = append(result, "COMPLETED")
	}
	return result
}
func hasAction(values []string, action string) bool {
	for _, value := range values {
		if value == action {
			return true
		}
	}
	return false
}
