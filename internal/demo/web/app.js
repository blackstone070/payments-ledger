"use strict";

const $ = (id) => document.getElementById(id);

// Builds elements from text only, so nothing from the server is parsed as HTML.
function el(tag, className, ...children) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  node.append(...children);
  return node;
}

const money = (cents, currency) =>
  new Intl.NumberFormat("en-US", { style: "currency", currency: currency.toUpperCase() }).format(cents / 100);

const ACCOUNTS = {
  platform_cash: "our balance at Stripe",
  customer_clearing: "paid, not settled yet",
  stripe_fees: "what Stripe charged",
  refunds_expense: "returned to customers",
  revenue: "what customers paid",
};

const RESULTS = {
  posted: ["good", "posted to the ledger"],
  no_entry: ["quiet", "accepted, nothing to post"],
  duplicate: ["good", "duplicate, ignored"],
  rejected: ["good", "rejected: invalid signature"],
  failed: ["bad", "failed"],
  lost: ["warn", "never arrived"],
};

async function request(path, body, headers = {}) {
  const response = await fetch(path, body === undefined ? {} : {
    method: "POST", headers: { "Content-Type": "application/json", ...headers }, body: JSON.stringify(body),
  });
  const data = await response.json().catch(() => ({}));
  if (!response.ok) {
    throw new Error(data.error?.message ?? `The server answered with status ${response.status}.`);
  }
  return { data, response };
}

function log(title, rows = []) {
  const list = el("ul", "", ...rows);
  $("log").querySelector(".empty")?.remove();
  $("log").prepend(el("li", "", el("p", "", title), list));
  while ($("log").children.length > 20) $("log").lastChild.remove();
}

const row = (left, className, right) => el("li", "", el("code", "", left), el("span", className, right));

const deliveryRows = (deliveries) => deliveries.map((d) => {
  const [className, text] = RESULTS[d.result];
  return row(d.type, className, d.status ? `${d.status}, ${text}` : text);
});

// Runs an action with its button disabled, then refreshes the page.
async function run(button, action) {
  button.disabled = true;
  try {
    await action();
  } catch (error) {
    log("That did not work", [el("li", "bad", error.message)]);
  } finally {
    button.disabled = false;
    await refresh();
  }
}

let last; // the latest payment request, so that it can be sent again

async function sendPayment({ key, body }) {
  const { data, response } = await request("/v1/payments", body, { "Idempotency-Key": key });
  return { data, replayed: response.headers.get("Idempotent-Replayed") === "true" };
}

$("create").addEventListener("submit", (e) => {
  e.preventDefault();
  run(e.submitter ?? $("create").querySelector(".primary"), async () => {
    last = {
      key: crypto.randomUUID?.() ?? `demo-${Date.now()}-${Math.random()}`,
      body: { amount: Math.round(Number($("amount").value) * 100), currency: "usd" },
    };
    const { data } = await sendPayment(last);
    log(`Payment created: ${money(data.amount, data.currency)}`, [
      row("POST /v1/payments", "good", "201, created"),
      el("li", "quiet", "Nothing is in the ledger yet: the customer has not paid."),
    ]);
    $("repeat").disabled = false;
  });
});

$("repeat").addEventListener("click", (e) => run(e.currentTarget, async () => {
  const { data, replayed } = await sendPayment(last);
  log("Same request sent again", [
    row("POST /v1/payments", replayed ? "good" : "warn",
      replayed ? `stored response replayed for ${data.id}` : `a new payment was created: ${data.id}`),
  ]);
}));

$("forge").addEventListener("click", (e) => run(e.currentTarget, async () => {
  const { data } = await request("/demo/forge", {});
  log("Forged webhook claiming a $10,000.00 payment", deliveryRows(data));
}));

$("redeliver").addEventListener("click", (e) => run(e.currentTarget, async () => {
  const { data } = await request("/demo/redeliver", {});
  log("Stripe redelivered the lost webhooks", deliveryRows(data));
}));

const KINDS = {
  missing_locally: "Missing from our ledger",
  missing_in_stripe: "Missing at Stripe",
  amount_mismatch: "Amounts differ",
  payment_not_cleared: "Payment not settled in the ledger",
};

$("reconcile").addEventListener("click", (e) => run(e.currentTarget, async () => {
  const { data } = await request("/demo/reconcile", {});
  if (data.ok) {
    log("Reconciled: ledger and Stripe agree", [
      el("li", "good", `Charges compared: ${data.charges_compared}. With refunds: ${data.refunded_charges_compared}.`),
    ]);
    return;
  }
  const rows = data.discrepancies.slice(0, 10).map((d) => {
    const side = d.stripe ?? d.ledger;
    return row(`${d.type} ${d.charge_id ?? d.payment_intent_id ?? ""}`, "bad", `${KINDS[d.kind]}, ${money(side.gross, d.currency)}`);
  });
  if (data.discrepancies.length > rows.length) rows.push(el("li", "quiet", `and ${data.discrepancies.length - rows.length} more`));
  log(`Reconciliation found ${data.discrepancies.length} ${data.discrepancies.length === 1 ? "problem" : "problems"}`, rows);
}));

function paymentItem(p) {
  const paid = p.status === "succeeded";
  const left = p.amount - p.refunded;
  const detail = el("span", "detail", `${p.id}, ${paid ? "paid" : "not paid"}`);
  if (p.refunded > 0) detail.append(`, ${money(p.refunded, p.currency)} refunded`);
  if (p.clearing !== 0) detail.append(el("span", "open", ", waiting for a webhook"));
  const item = el("li", "", el("div", "info", el("span", "amount", money(p.amount, p.currency)), detail));

  const act = (label, title, path, body) => {
    const button = el("button", "", label);
    button.addEventListener("click", () => run(button, async () => {
      const { data } = await request(path, { payment_id: p.id, delivery: $("mode").value, ...body });
      log(title, deliveryRows(data));
    }));
    item.append(button);
  };
  if (!paid) {
    act("Pay", `Customer paid ${money(p.amount, p.currency)}`, "/demo/pay");
  } else if (left > 0) {
    const half = Math.ceil(left / 2);
    if (half < left) act("Refund half", `Refunded ${money(half, p.currency)}`, "/demo/refund", { amount: half });
    act(p.refunded ? "Refund rest" : "Refund all", `Refunded ${money(left, p.currency)}`, "/demo/refund", { amount: left });
  }
  return item;
}

function entryItem(entry) {
  const lines = entry.accounts.map((account, i) => {
    const amount = entry.amounts[i];
    return el("div", amount < 0 ? "credit" : "", el("span", "", account),
      el("span", "num", `${amount < 0 ? "credit" : "debit"} ${money(Math.abs(amount), entry.currency)}`));
  });
  return el("div", "entry", el("code", "quiet", entry.ref), ...lines);
}

async function refresh() {
  let state;
  try {
    state = (await request("/demo/state")).data;
  } catch {
    $("verdict").className = "bad";
    $("verdict").textContent = "The demo cannot be reached. Retrying.";
    return;
  }
  const t = state.totals;
  const balanced = t.ledger_sum === 0 && t.unbalanced_entries === 0;
  $("sum").textContent = (t.ledger_sum / 100).toFixed(2);
  $("verdict").className = balanced ? "good" : "bad";
  $("verdict").textContent = balanced ? "Balanced" : `${t.unbalanced_entries} unbalanced entries`;
  $("n-payments").textContent = t.payments;
  $("n-events").textContent = t.events;
  $("n-entries").textContent = t.entries;
  $("redeliver").hidden = t.lost_webhooks === 0;
  $("redeliver").textContent = `Redeliver lost webhooks (${t.lost_webhooks})`;

  $("payments").replaceChildren(...(state.payments.length ? state.payments.map(paymentItem)
    : [el("li", "empty", "No payments yet. Create the first one.")]));
  $("accounts").replaceChildren(...(state.accounts.length ? state.accounts.map((a) => el("tr", "",
    el("td", "", a.account, el("small", "", ACCOUNTS[a.account])),
    ...[a.debits, a.credits, a.balance].map((n) => el("td", "num", money(n, a.currency)))))
    : [el("tr", "", Object.assign(el("td", "empty", "Empty until a payment is paid."), { colSpan: 4 }))]));
  $("entries").replaceChildren(...(state.entries.length ? state.entries.map(entryItem)
    : [el("p", "empty", "Nothing posted yet.")]));
}

refresh();
// Show what other visitors do, but not while the tab is hidden or a button is
// in use: replacing the list would move things under the pointer.
setInterval(() => {
  if (!document.hidden && !document.querySelector("button:disabled:not(#repeat)") && !$("payments").matches(":hover, :focus-within")) refresh();
}, 10000);
