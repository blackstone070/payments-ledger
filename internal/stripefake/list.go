package stripefake

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"
)

// listBalanceTransactions supports what the reconciliation job uses: a created
// range, cursor pagination, newest first, and expand[]=data.source.
func (s *Server) listBalanceTransactions(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if failure := s.nextFailure(); failure != nil {
		writeFailure(w, *failure)
		return
	}

	query := r.URL.Query()
	from, _ := strconv.ParseInt(query.Get("created[gte]"), 10, 64)
	to, _ := strconv.ParseInt(query.Get("created[lt]"), 10, 64)
	limit, _ := strconv.Atoi(query.Get("limit"))

	var matches []BalanceTransaction
	for _, bt := range s.balances {
		if bt.Created >= from && bt.Created < to {
			matches = append(matches, bt)
		}
	}
	slices.SortFunc(matches, func(a, b BalanceTransaction) int {
		return cmp.Or(cmp.Compare(b.Created, a.Created), cmp.Compare(b.ID, a.ID))
	})
	if cursor := query.Get("starting_after"); cursor != "" {
		i := slices.IndexFunc(matches, func(bt BalanceTransaction) bool { return bt.ID == cursor })
		matches = matches[i+1:]
	}
	hasMore := len(matches) > limit
	if hasMore {
		matches = matches[:limit]
	}

	expand := query.Get("expand[0]") == "data.source" || query.Get("expand[]") == "data.source"
	data := []any{}
	for _, bt := range matches {
		data = append(data, struct {
			BalanceTransaction
			Source any `json:"source"`
		}{bt, s.source(bt, expand)})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list", "url": "/v1/balance_transactions", "has_more": hasMore, "data": data,
	})
}

func (s *Server) source(bt BalanceTransaction, expand bool) any {
	switch {
	case bt.ChargeID == "":
		return nil
	case !expand:
		return cmp.Or(bt.RefundID, bt.ChargeID)
	case bt.RefundID != "":
		return map[string]any{"id": bt.RefundID, "object": "refund", "charge": bt.ChargeID}
	default:
		return map[string]any{
			"id": bt.ChargeID, "object": "charge", "payment_intent": s.charges[bt.ChargeID].PaymentIntentID,
		}
	}
}
