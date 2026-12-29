"use strict";

const $ = (id) => document.getElementById(id);
const view = $("view");

// Makes an element. Text always goes in as text, never as HTML, because user names come from outside.
function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...children.flat().filter((c) => c != null));
  return node;
}

function svg(tag, attributes, ...children) {
  const node = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [name, value] of Object.entries(attributes)) node.setAttribute(name, value);
  node.append(...children);
  return node;
}

const count = new Intl.NumberFormat("en-US");
const cents = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
const small = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 6 });
// One reply often costs less than a cent, so small amounts show more digits.
const usd = (n) => (n !== 0 && n < 1 ? small : cents).format(n);
const when = (t) => new Date(t).toLocaleString([], { dateStyle: "medium", timeStyle: "medium" });
const sum = (list, field) => list.reduce((total, item) => total + item[field], 0);

class SignedOut extends Error {}

async function api(path, method = "GET", body) {
  let response;
  try {
    response = await fetch("/admin/api/" + path, {
      method,
      headers: { Authorization: "Bearer " + sessionStorage.getItem("key") },
      body: body && JSON.stringify(body),
    });
  } catch {
    throw new Error("The gateway is not answering.");
  }
  const data = await response.json().catch(() => ({}));
  if (response.status === 401) {
    signOut(data.error?.message);
    throw new SignedOut();
  }
  if (!response.ok) {
    const message = data.error?.message || "the gateway answered " + response.status;
    throw new Error(message[0].toUpperCase() + message.slice(1) + ".");
  }
  return data;
}

function table(heads, rows, empty) {
  const cell = (tag, content, i) => el(tag, { className: heads[i].number ? "number" : "" }, content);
  return el("div", { className: "table" }, rows.length
    ? el("table", {},
      el("thead", {}, el("tr", {}, heads.map((h, i) => cell("th", h.name ?? h, i)))),
      el("tbody", {}, rows.map((r) => el("tr", {}, r.map((c, i) => cell("td", c, i))))))
    : el("p", { className: "note" }, empty));
}
const num = (name) => ({ name, number: true });

// Runs an action behind a button and shows its error next to it.
async function run(button, action) {
  const error = button.parentElement.querySelector(".error") || button.parentElement.appendChild(el("p", { className: "error", role: "alert" }));
  error.textContent = "";
  button.disabled = true;
  try {
    await action();
  } catch (e) {
    if (!(e instanceof SignedOut)) error.textContent = e.message;
  }
  button.disabled = false;
}

const STATUS = {
  ok: ["Complete", "good"],
  failed: ["Failed", "bad"],
  interrupted: ["Cut off", "warn"],
  lost: ["Lost", "warn"],
};
const status = (s) => el("span", { className: "nowrap " + (STATUS[s]?.[1] ?? "") }, STATUS[s]?.[0] ?? s);

// ---- Overview

function group(totals, field) {
  const groups = Map.groupBy(totals, (t) => t[field]);
  return [...groups].map(([name, list]) => ({
    name, requests: sum(list, "requests"), tokens: sum(list, "tokens"), cost: sum(list, "cost_usd"),
  })).sort((a, b) => b.cost - a.cost || b.requests - a.requests);
}

function chart(days) {
  const width = Math.max(300, view.clientWidth - 74), height = 200, left = 64, bottom = 24, top = 12;
  const highest = Math.max(...days.map((d) => d.cost));
  const step = (width - left) / days.length;
  const y = (cost) => height - bottom - (cost / highest) * (height - bottom - top);
  const tip = el("div", { className: "tip", hidden: true });
  const picture = svg("svg", { viewBox: `0 0 ${width} ${height}`, role: "group", "aria-label": "Spending per day" });
  for (const value of [0, highest / 2, highest]) {
    picture.append(svg("line", { x1: left, x2: width, y1: y(value), y2: y(value) }),
      svg("text", { x: left - 8, y: y(value) + 4, "text-anchor": "end" }, usd(Number(value.toPrecision(2)))));
  }
  days.forEach((d, i) => {
    const x = left + i * step, bar = Math.min(24, step - 2), h = height - bottom - y(d.cost);
    const text = `${d.day}: ${usd(d.cost)}, ${count.format(d.requests)} requests`;
    const r = Math.min(4, h), bx = x + (step - bar) / 2, by = y(d.cost);
    const mark = svg("g", { tabindex: 0, role: "img", "aria-label": text },
      svg("rect", { class: "hit", x, y: top, width: step, height: height - bottom - top }),
      svg("path", { class: "bar", d: `M${bx},${by + h}V${by + r}q0,${-r} ${r},${-r}H${bx + bar - r}q${r},0 ${r},${r}V${by + h}Z` }));
    const show = () => {
      tip.textContent = text;
      tip.hidden = false;
      const box = picture.parentElement, half = tip.offsetWidth / 2 + 8;
      const at = 16 + ((x + step / 2) / width) * picture.clientWidth;
      tip.style.left = Math.min(Math.max(at, half), box.clientWidth - half) + "px";
    };
    mark.addEventListener("pointerenter", show);
    mark.addEventListener("focus", show);
    mark.addEventListener("pointerleave", () => { tip.hidden = true; });
    mark.addEventListener("blur", () => { tip.hidden = true; });
    picture.append(mark);
    if (i % 5 === 0) picture.append(svg("text", { x: x + step / 2, y: height - 6, "text-anchor": "middle" }, String(i + 1)));
  });
  return el("div", { className: "chart" }, picture, tip,
    el("details", {}, el("summary", {}, "Show as a table"),
      table(["Day", num("Requests"), num("Cost")], days.map((d) => [d.day, count.format(d.requests), usd(d.cost)]))));
}

function providerState(p) {
  if (!p.key_set) return el("span", {}, "No API key");
  if (!p.used) return el("span", {}, "Not used by any model");
  if (p.paused) return el("span", { className: "bad" }, "Paused after repeated failures");
  return el("span", { className: "good" }, "No repeated failures");
}

async function overview() {
  const data = await api("overview");
  const { totals } = data;
  const requests = sum(totals, "requests");
  const problems = sum(totals.filter((t) => t.status !== "ok"), "requests");
  const days = Array.from({ length: Number(data.today.slice(8)) }, (_, i) => {
    const day = `${data.month}-${String(i + 1).padStart(2, "0")}`;
    const list = totals.filter((t) => t.day === day);
    return { day, cost: sum(list, "cost_usd"), requests: sum(list, "requests") };
  });
  const month = new Date(data.month + "-01T00:00Z").toLocaleString("en", { month: "long", year: "numeric", timeZone: "UTC" });
  const figure = (name, value) => el("div", {}, el("dt", {}, name), el("dd", {}, value));
  const rows = (field) => group(totals, field).map((g) => [g.name || "No provider answered", count.format(g.requests), count.format(g.tokens), usd(g.cost)]);
  const heads = (name) => [name, num("Requests"), num("Tokens"), num("Cost")];
  return [
    el("div", { className: "title" }, el("h1", {}, month), el("p", { className: "hint" }, "Days and months are in UTC.")),
    data.unsent_events > 0 ? el("p", { className: "error", role: "alert" },
      `${count.format(data.unsent_events)} usage events can't be sent. New requests are refused until NATS is back.`) : null,
    el("dl", { className: "figures" },
      figure("Spent", usd(sum(totals, "cost_usd"))),
      figure("Requests", count.format(requests)),
      figure("Tokens", count.format(sum(totals, "tokens"))),
      figure("Not completed", count.format(problems))),
    el("section", {}, el("h2", {}, "Spending per day"),
      days.some((d) => d.cost > 0) ? chart(days) : table([], [], "Nothing was spent this month. Replies from models with a price show up here.")),
    el("section", {}, el("h2", {}, "Models"), table(heads("Model"), rows("model"), "No requests this month.")),
    el("section", {}, el("h2", {}, "Providers"),
      table(["Provider", "Type", "State on this gateway"], data.providers.map((p) => [p.name, p.type, providerState(p)])),),
    el("section", {}, el("h2", {}, "Answered by"), table(heads("Provider"), rows("provider"), "No requests this month.")),
  ];
}

// ---- Users

function newKey(name, key) {
  const copy = el("button", { type: "button", className: "primary" }, "Copy key");
  copy.onclick = () => run(copy, async () => {
    try {
      await navigator.clipboard.writeText(key);
    } catch {
      throw new Error("The browser did not allow copying. Select the key and copy it yourself.");
    }
    copy.textContent = "Copied";
  });
  const box = el("div", { className: "notice", role: "status" },
    el("strong", {}, "New key for " + name),
    el("code", {}, key),
    el("p", { className: "hint" }, "Copy it now. It can't be shown again."),
    el("div", { className: "row" }, copy, el("button", { type: "button", onclick: () => box.remove() }, "Done")));
  return box;
}

function userRow(user, notices) {
  const budget = el("input", { className: "amount", type: "number", min: "0.01", max: "1000000", step: "any", required: true, value: user.budget_usd });
  budget.setAttribute("aria-label", "Monthly budget of " + user.name + " in US dollars");
  const save = el("button", {}, "Save");
  const form = el("form", { className: "row" }, budget, save);
  form.onsubmit = (e) => {
    e.preventDefault();
    run(save, async () => {
      await api(`users/${user.id}/budget`, "PUT", { budget_usd: Number(budget.value) });
      await render();
    });
  };
  const add = el("button", { type: "button" }, "New key");
  add.onclick = () => run(add, async () => {
    const { key } = await api(`users/${user.id}/keys`, "POST");
    await render();
    view.querySelector(".notices").append(newKey(user.name, key));
  });
  const keys = user.keys.map((k) => {
    const line = el("div", { className: k.revoked_at ? "revoked" : "" }, el("code", { title: "Created " + when(k.created_at) }, k.prefix + "…"));
    if (k.revoked_at) {
      line.append(el("span", { className: "hint" }, "Revoked"));
      return line;
    }
    const revoke = el("button", { type: "button", className: "danger" }, "Revoke");
    revoke.setAttribute("aria-label", "Revoke key " + k.prefix);
    revoke.onclick = () => {
      if (!confirm(`Revoke ${k.prefix}… of ${user.name}?\n\nApplications that use it stop working within 30 seconds. This can't be undone.`)) return;
      run(revoke, async () => {
        await api("keys/" + encodeURIComponent(k.prefix), "DELETE");
        await render();
      });
    };
    line.append(revoke);
    return line;
  });
  const meter = el("meter", { max: user.budget_usd || 1, high: user.budget_usd * 0.9, optimum: 0, value: user.spent_usd });
  meter.setAttribute("aria-label", "Part of the budget that is spent");
  return [
    el("a", { href: "#/requests?user=" + encodeURIComponent(user.name) }, user.name),
    count.format(user.requests),
    el("div", {}, usd(user.spent_usd), meter),
    form,
    el("div", { className: "keys" }, keys, el("div", {}, add)),
  ];
}

async function users() {
  const data = await api("users");
  const name = el("input", { id: "new-name", required: true, maxLength: 100, autocomplete: "off" });
  const budget = el("input", { id: "new-budget", className: "amount", type: "number", min: "0.01", max: "1000000", step: "any", required: true });
  const create = el("button", { className: "primary" }, "Create user");
  const form = el("form", { className: "row" },
    el("div", { className: "field" }, el("label", { htmlFor: "new-name" }, "Name"), name),
    el("div", { className: "field" }, el("label", { htmlFor: "new-budget" }, "Monthly budget, US dollars"), budget), create);
  form.onsubmit = (e) => {
    e.preventDefault();
    run(create, async () => {
      const { key } = await api("users", "POST", { name: name.value, budget_usd: Number(budget.value) });
      const box = newKey(name.value.trim(), key);
      await render();
      view.querySelector(".notices").append(box);
    });
  };
  return [
    el("div", { className: "title" }, el("h1", {}, "Users"), el("p", { className: "hint" }, "Changes reach every gateway within 30 seconds.")),
    el("div", { className: "notices" }),
    el("section", {}, el("h2", {}, "New user"), form),
    table(["User", num("Requests this month"), "Spent this month", "Monthly budget, US dollars", "Keys"], data.users.map((u) => userRow(u)),
      "No users yet. Create the first one above, and give its key to your application."),
  ];
}

// ---- Requests

async function requests(params) {
  const [data, people] = await Promise.all([api("requests?" + params), api("users")]);
  const go = (changes) => {
    const next = new URLSearchParams(params);
    for (const [k, v] of Object.entries(changes)) v ? next.set(k, v) : next.delete(k);
    location.hash = "#/requests" + (next.size ? "?" + next : "");
  };
  const filter = (id, label, options) => {
    const select = el("select", { id, onchange: () => go({ [id]: select.value, before: "" }) },
      options.map(([value, text]) => el("option", { value, selected: value === (params.get(id) ?? "") }, text)));
    return el("div", { className: "field" }, el("label", { htmlFor: id }, label), select);
  };
  const rows = data.requests.map((r) => [
    el("div", { className: "nowrap" }, when(r.created_at), el("br"), el("code", {}, r.id.slice(0, 14) + "…")),
    r.user, r.model,
    r.provider ? el("div", {}, r.provider, el("div", { className: "hint" }, r.provider_model)) : "None",
    status(r.status), count.format(r.input_tokens), count.format(r.output_tokens),
    el("div", {}, usd(r.cost_usd), r.estimated && r.status !== "failed" ? el("div", { className: "hint" }, "Estimated") : null),
  ]);
  data.requests.forEach((r, i) => { rows[i][0].querySelector("code").title = r.id; });
  const last = data.requests.at(-1);
  return [
    el("div", { className: "title" }, el("h1", {}, "Requests"), el("div", { className: "row" },
      filter("user", "User", [["", "All users"], ...people.users.map((u) => [u.name, u.name])]),
      filter("status", "Result", [["", "All results"], ...Object.entries(STATUS).map(([k, v]) => [k, v[0]])]),
      el("button", { type: "button", onclick: render }, "Refresh"))),
    table(["Time", "User", "Model", "Answered by", "Result", num("Tokens in"), num("Tokens out"), num("Cost")], rows,
      params.size ? "No request matches these filters." : "No requests yet. They show up here a moment after they finish."),
    el("div", { className: "row" },
      params.get("before") ? el("button", { type: "button", onclick: () => go({ before: "" }) }, "Newest") : null,
      data.more ? el("button", { type: "button", onclick: () => go({ before: last.id }) }, "Older") : null),
  ];
}

// ---- Pages

const pages = { overview, users, requests };
let turn = 0;

async function render() {
  const mine = ++turn;
  const [name, query] = location.hash.slice(2).split("?");
  const page = pages[name] ? name : "overview";
  for (const a of document.querySelectorAll("nav a")) {
    a.hash === "#/" + page ? a.setAttribute("aria-current", "page") : a.removeAttribute("aria-current");
  }
  view.setAttribute("aria-busy", "true");
  let content;
  try {
    content = await pages[page](new URLSearchParams(query));
  } catch (e) {
    if (e instanceof SignedOut) return;
    content = [el("p", { className: "error", role: "alert" }, e.message),
      el("div", {}, el("button", { type: "button", onclick: render }, "Try again"))];
  }
  if (mine !== turn) return; // another page was opened in the meantime
  view.removeAttribute("aria-busy");
  view.replaceChildren(...content.filter(Boolean));
}

function open() {
  const signedIn = sessionStorage.getItem("key") !== null;
  $("login").hidden = signedIn;
  $("app").hidden = !signedIn;
  if (!signedIn) return $("admin-key").focus();
  view.replaceChildren(el("p", { className: "hint" }, "Loading…"));
  render();
}

function signOut(message = "") {
  sessionStorage.removeItem("key");
  turn++;
  view.replaceChildren();
  $("login-error").textContent = message;
  open();
}

$("login-form").onsubmit = (e) => {
  e.preventDefault();
  sessionStorage.setItem("key", $("admin-key").value);
  $("admin-key").value = "";
  $("login-error").textContent = "";
  open();
};
$("sign-out").onclick = () => signOut();
addEventListener("hashchange", () => {
  if (sessionStorage.getItem("key") === null) return;
  view.replaceChildren(el("p", { className: "hint" }, "Loading…"));
  render().then(() => view.focus());
});
// The overview keeps itself up to date. Pages with forms don't, that would delete what is being typed.
setInterval(() => {
  const busy = view.contains(document.activeElement) && document.activeElement !== view;
  if (document.hidden || busy || $("app").hidden || !/^(#\/overview)?$/.test(location.hash) || view.querySelector("details[open]")) return;
  render();
}, 10000);
open();
