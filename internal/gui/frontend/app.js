// GMigrate wizard. Talks to the Go back end through Wails:
// window.go.gui.App.<Method>() returns a promise, and
// window.runtime.EventsOn(name, fn) receives "progress", "log" and "done".
// Everything is inside a function so nothing here can overwrite
// window.go, where Wails puts the bindings.
(() => {
"use strict";

const api = () => window.go.gui.App;
const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

const sections = $$("main > section");
const order = sections.map((s) => s.dataset.step);
let info = null;
let current = "welcome";

function showError(msg) {
  const box = $("#error");
  box.textContent = String(msg && msg.message ? msg.message : msg);
  box.hidden = false;
  clearTimeout(showError.t);
  showError.t = setTimeout(() => (box.hidden = true), 12000);
}

function buildSteps() {
  $("#steps").innerHTML = "";
  for (const s of sections) {
    const li = document.createElement("li");
    li.textContent = s.dataset.title;
    li.dataset.step = s.dataset.step;
    $("#steps").append(li);
  }
}

function goTo(step) {
  current = step;
  const idx = order.indexOf(step);
  for (const s of sections) s.classList.toggle("active", s.dataset.step === step);
  for (const li of $$("#steps li")) {
    const i = order.indexOf(li.dataset.step);
    li.toggleAttribute("aria-current", i === idx);
    if (i === idx) li.setAttribute("aria-current", "step");
    li.classList.toggle("done", i < idx);
  }
  const first = $("section.active button.primary:not(:disabled)") || $("section.active button");
  if (first) first.focus();
}

function render() {
  $("#profile").textContent = `Profile: ${info.profile} · ${info.version}`;
  for (const role of ["old", "new"]) {
    const email = role === "old" ? info.oldEmail : info.newEmail;
    const p = $(`[data-account="${role}"]`);
    p.textContent = email ? `Signed in as ${email}` : "Not signed in yet";
    p.classList.toggle("ok", !!email);
    $(`[data-signin="${role}"]`).textContent = email ? "Sign in again" : "Sign in";
    for (const b of $$(`[data-needs="${role}"]`)) b.disabled = !email;
  }
  const last = [];
  for (const [name, r] of [["Gmail", info.gmail], ["Drive", info.drive]]) {
    if (!r) continue;
    const what = { completed: "finished", stopped: "stopped before the end", interrupted: "stopped before the end", failed: "ended with an error" }[r.outcome] || r.outcome;
    let line = `${name}: last copy ${r.when}, ${what}; ${r.copied} copied`;
    if (r.failed) line += `, ${r.failed} failed`;
    if (r.outcome === "stopped" || r.outcome === "interrupted") line += ". Copy again to carry on.";
    last.push(line);
  }
  $("#last-runs").textContent = last.join("\n");
  $("#last-runs").hidden = last.length === 0;
  const prefix = $("#opt-prefix");
  if (info.labelPrefix !== null && info.labelPrefix !== undefined) {
    prefix.value = info.labelPrefix;
    prefix.disabled = true;
    $("#prefix-note").textContent = "Fixed by the first copy.";
  }
}

async function refresh() {
  info = await api().Info();
  render();
}

// The address goes on its own account's step, whichever step is showing,
// so it is there when the person comes back to it.
function onSignInURL(ev) {
  const box = $(`section[data-step="${ev.role}"] [data-signin-url]`);
  if (!box) return;
  $("code", box).textContent = ev.url;
  box.hidden = false;
}

async function signIn(role, btn) {
  const section = btn.closest("section");
  const cancel = $("[data-cancel-signin]", section);
  btn.disabled = true;
  cancel.hidden = false;
  $("[data-signin-url]", section).hidden = true;
  try {
    await api().SignIn(role);
    await refresh();
  } catch (e) {
    showError(e);
  } finally {
    btn.disabled = false;
    cancel.hidden = true;
    $("[data-signin-url]", section).hidden = true;
  }
}

async function checkSpace() {
  const btn = $("#check");
  btn.disabled = true;
  $("#verdict").textContent = "Checking…";
  try {
    const sp = await api().CheckSpace();
    for (const td of $$("#space [data-f]")) td.textContent = sp[td.dataset.f];
    if (sp.unlimited) $('#space [data-f="newFree"]').textContent = "no limit";
    $("#space").hidden = false;
    $("#verdict").textContent = sp.verdict;
    $("#opt-gmail").checked = true;
    $("#opt-drive").checked = sp.fitsDrive;
  } catch (e) {
    $("#verdict").textContent = "";
    showError(e);
  } finally {
    btn.disabled = false;
  }
}

function bar(service) {
  let el = $(`#bars [data-service="${service}"]`);
  if (!el) {
    el = document.createElement("div");
    el.className = "bar";
    el.dataset.service = service;
    el.innerHTML = '<div class="label"><b></b><span></span></div><div class="track"><div class="fill"></div></div>';
    $("b", el).textContent = service;
    $("#bars").append(el);
  }
  return el;
}

function onProgress(p) {
  const el = bar(p.service);
  const handled = p.copied + p.updated + p.already + p.failed;
  el.classList.toggle("listing", p.phase === "listing");
  const pct = p.phase === "done" ? 100 : p.found ? Math.min(100, (100 * handled) / p.found) : 0;
  if (p.phase !== "listing") $(".fill", el).style.width = pct + "%";
  const parts = [`${p.found} found`, `${p.copied} copied`];
  if (p.updated) parts.push(`${p.updated} updated`);
  if (p.already) parts.push(`${p.already} already there`);
  if (p.failed) parts.push(`${p.failed} failed`);
  $("span", el).textContent = (p.phase === "listing" ? "Looking… " : "") + parts.join(", ");
}

function onLog(line) {
  const log = $("#log");
  const t = new Date().toLocaleTimeString();
  log.textContent += `${t}  ${line}\n`;
  log.scrollTop = log.scrollHeight;
}

function onDone(res) {
  $("#stop").disabled = false;
  const box = $("#results");
  box.innerHTML = "";
  let bad = false;
  for (const r of res.results || []) {
    const div = document.createElement("div");
    div.className = "result" + (r.error ? " bad" : "");
    const h = document.createElement("h3");
    h.textContent = r.service;
    div.append(h);
    const add = (text, cls) => {
      const p = document.createElement("p");
      p.textContent = text;
      if (cls) p.className = cls;
      div.append(p);
    };
    if (r.summary) add(r.summary);
    if (r.error) { add(r.error, "err"); bad = true; }
    for (const n of r.notes || []) add(n);
    if (r.report) {
      const b = document.createElement("button");
      b.textContent = "Open report";
      b.addEventListener("click", () => api().OpenReport(r.report).catch(showError));
      div.append(b);
    }
    box.append(div);
  }
  const stopped = (res.results || []).some((r) => r.stopped);
  $("#report-title").textContent = bad ? "Finished with problems" : stopped ? "Stopped" : "Done";
  refresh().catch(showError);
  goTo("report");
}

async function start() {
  const opt = {
    gmail: $("#opt-gmail").checked,
    drive: $("#opt-drive").checked,
    labelPrefix: $("#opt-prefix").value,
    includeSpamTrash: $("#opt-spam").checked,
    driveFolder: $("#opt-folder").value,
    skipSpaceCheck: $("#opt-skipspace").checked,
  };
  $("#bars").innerHTML = "";
  $("#log").textContent = "";
  try {
    await api().Start(opt);
    goTo("run");
  } catch (e) {
    showError(e);
  }
}

function wire() {
  for (const b of $$("[data-next]")) b.addEventListener("click", () => goTo(order[order.indexOf(current) + 1]));
  for (const b of $$("[data-back]")) b.addEventListener("click", () => goTo(order[order.indexOf(current) - 1]));
  for (const b of $$("[data-goto]")) b.addEventListener("click", () => goTo(b.dataset.goto));
  for (const b of $$("[data-signin]")) b.addEventListener("click", () => signIn(b.dataset.signin, b));
  for (const b of $$("[data-cancel-signin]")) b.addEventListener("click", () => api().CancelSignIn());
  $("#check").addEventListener("click", checkSpace);
  $("#start").addEventListener("click", start);
  $("#again").addEventListener("click", start);
  $("#stop").addEventListener("click", () => {
    $("#stop").disabled = true;
    onLog("Stopping after the items in progress…");
    api().Stop();
  });
  window.runtime.EventsOn("progress", onProgress);
  window.runtime.EventsOn("log", onLog);
  window.runtime.EventsOn("done", onDone);
  window.runtime.EventsOn("signinurl", onSignInURL);
}

async function main() {
  buildSteps();
  wire();
  try {
    await refresh();
  } catch (e) {
    showError(e);
  }
  // Returning people go straight to the choices; a run in progress shows.
  if (info && info.running) goTo("run");
  else if (info && info.oldEmail && info.newEmail && (info.gmail || info.drive)) goTo("choose");
  else goTo("welcome");
}

main();
})();
