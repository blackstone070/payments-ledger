package reconcile

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"
	"time"
)

// WriteText prints the report for people. Use the JSON form for machines.
func (r Report) WriteText(out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "Window:\t%s to %s\n", r.From.Format(time.RFC3339), r.To.Format(time.RFC3339))
	fmt.Fprintf(w, "Stripe transactions:\t%d\n", r.StripeTransactions)
	fmt.Fprintf(w, "Charges compared:\t%d\n", r.ChargesCompared)
	fmt.Fprintf(w, "Refunded charges compared:\t%d\n", r.RefundsCompared)
	for _, t := range slices.Sorted(maps.Keys(r.NotCompared)) {
		fmt.Fprintf(w, "Not compared (%s):\t%d\n", t, r.NotCompared[t])
	}
	if len(r.ChargeTotals) > 0 {
		fmt.Fprintln(w, "\nCHARGES\tSIDE\tGROSS\tFEE\tNET")
		for _, t := range r.ChargeTotals {
			fmt.Fprintf(w, "%s\tstripe\t%d\t%d\t%d\n", t.Currency, t.Stripe.Gross, t.Stripe.Fee, t.Stripe.Net)
			fmt.Fprintf(w, "%s\tledger\t%d\t%d\t%d\n", t.Currency, t.Ledger.Gross, t.Ledger.Fee, t.Ledger.Net)
		}
	}
	if r.OK {
		fmt.Fprintln(w, "\nResult: OK, no discrepancies")
		return w.Flush()
	}
	fmt.Fprintln(w, "\nPROBLEM\tTYPE\tCURRENCY\tSTRIPE (gross/fee/net)\tLEDGER (gross/fee/net)\tIDS")
	for _, d := range r.Discrepancies {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s %s %s\n", d.Kind, d.Type, d.Currency,
			d.Stripe, d.Ledger, d.PaymentIntentID, d.ChargeID, d.BalanceTransactionID)
	}
	fmt.Fprintf(w, "\nResult: %d discrepancies\n", len(r.Discrepancies))
	return w.Flush()
}

// String prints a dash for a side that has no record.
func (a *Amounts) String() string {
	if a == nil {
		return "-"
	}
	return fmt.Sprintf("%d/%d/%d", a.Gross, a.Fee, a.Net)
}
