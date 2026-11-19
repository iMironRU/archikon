"use strict";
// Каркас: шапка (телефон), боковое меню (десктоп), нижнее меню (телефон),
// маршруты, самообновление экрана и запуск. Подключается последним.
//
// Маршрут — в адресе после #: #/overview, #/bases, #/base/<id>, #/copies,
// #/restore/<id>, #/policies, #/storage, #/alerts, #/settings, #/more. Хэш, а не путь: оболочка одна,
// service worker держит её офлайн, сервер про маршруты ничего не знает.

// Меню: на телефоне пять пунктов (README дизайна), остальное — в «Ещё». На
// десктопе хранилища — отдельным пунктом: внутри «Политик» их не находили.
const NAV = [
  { key: "overview", label: "Обзор", icon: "home", phone: true, desk: true },
  { key: "bases", label: "Базы", icon: "database", phone: true, desk: true },
  { key: "copies", label: "Копии", icon: "copies", phone: true, desk: true },
  // Задачи — история запусков: ночью нужен ответ «что шло и что упало»,
  // а не только каталог точек (v1.38).
  { key: "tasks", label: "Задачи", icon: "clock", phone: true, desk: true },
  { key: "policies", label: "Политики", icon: "policy", desk: true },
  { key: "storage", label: "Хранилища", icon: "folder", desk: true },
  { key: "alerts", label: "Алерты", icon: "bell", phone: true, desk: true },
  { key: "settings", label: "Настройки", icon: "settings", desk: true },
  { key: "more", label: "Ещё", icon: "more", phone: true },
];

const ROUTES = {
  overview: (arg, opts) => renderOverview(opts),
  bases: (arg, opts) => renderBases(opts),
  base: (arg, opts) => renderBase(arg, opts),
  restore: (arg, opts) => renderRestore(arg, opts),
  copies: (arg, opts) => renderCopies(opts),
  tasks: (arg, opts) => renderTasks(opts),
  policies: (arg, opts) => renderPolicies("policies", opts),
  storage: (arg, opts) => renderPolicies("storage", opts),
  alerts: (arg, opts) => renderAlerts(opts),
  settings: (arg, opts) => renderSettings(arg, opts),
  protect: (arg, opts) => renderProtectBatch(opts),
  more: () => renderMore(),
};

// Какой пункт меню подсвечен на маршруте. На телефоне политики и настройки
// живут в «Ещё».
const NAV_OF = { base: "bases", restore: "bases", protect: "bases" };
const PHONE_NAV_OF = { base: "bases", restore: "bases", protect: "bases", policies: "more", storage: "more", settings: "more", tasks: "tasks" };

function parseRoute() {
  const [name, ...rest] = location.hash.replace(/^#\/?/, "").split("/");
  return {
    name: ROUTES[name] ? name : "overview",
    arg: rest.length ? decodeURIComponent(rest.join("/")) : null,
  };
}

const routeHash = (name, arg) => "#/" + name + (arg ? "/" + encodeURIComponent(arg) : "");

// go — перейти на экран. На тот же адрес — просто перерисовать.
function go(name, arg) {
  const hash = routeHash(name, arg);
  if (location.hash === hash) reroute();
  else location.hash = hash;
}

// reroute — отрисовать экран по текущему адресу. Формы старых экранов
// рисуются поверх маршрута, не меняя адрес: после сохранения reroute()
// возвращает туда, откуда форму открыли.
function reroute({ soft = false } = {}) {
  clearTimeout(refreshTimer);
  const prev = App.route?.name;
  App.route = parseRoute();
  // Ушли с раздела — открытая там форма закрывается: вернувшись, человек
  // ждёт список, а не полузаполненную форму.
  if (prev !== App.route.name) PolicyUI.panel = null;
  document.body.dataset.route = App.route.name;
  markNav();
  if (!soft) window.scrollTo(0, 0);
  ROUTES[App.route.name](App.route.arg, { soft });
  if (!soft) refreshBadges();
}

// Совместимость со старыми экранами: showScreen("sources") и т. п.
function showScreen(name) {
  go({ sources: "bases", catalog: "copies" }[name] || name);
}

window.addEventListener("hashchange", () => {
  if (document.body.classList.contains("shell")) reroute();
});

// ── Самообновление ────────────────────────────────────────────────────────

// scheduleRefresh — экран обновляет себя сам: пока что-то идёт — каждые 10 с,
// иначе раз в минуту; ночью оператор не должен жать «обновить». Не трогаем,
// пока открыт диалог, человек печатает или вкладка скрыта: перерисовка
// стёрла бы ввод. Форма поверх экрана — тоже render, и таймер это видит.
// delay — свой период (ход восстановления — раз в 2 с).
let refreshTimer = null;
function scheduleRefresh(busy, delay) {
  clearTimeout(refreshTimer);
  const shown = App.renders, hash = location.hash;
  refreshTimer = setTimeout(() => {
    if (location.hash !== hash || App.renders !== shown) return;
    const typing = document.activeElement?.matches?.("input, textarea, select");
    if (document.hidden || $(".overlay") || typing) return scheduleRefresh(busy, delay);
    reroute({ soft: true });
  }, delay || (busy ? 10000 : 60000));
}
// refreshWhile — прежнее имя для старых экранов.
const refreshWhile = (busy) => { if (busy) scheduleRefresh(true); };

// ── Хром: шапка, меню, бейджи, свежесть ───────────────────────────────────

function buildChrome() {
  const brand = (host) => el("div", { className: "brand" },
    el("span", { className: "mark" }, icon("shield", 18)),
    el("div", { className: "brand-text" }, el("div", { className: "name" }, "Архикон"), host));

  $("#sidebar").replaceChildren(
    brand(el("div", { className: "host", id: "sb-host" })),
    el("nav", { className: "side-nav" }, ...NAV.filter((n) => n.desk).map((n) =>
      el("a", { href: routeHash(n.key), dataset: { nav: n.key } },
        icon(n.icon, 18), el("span", { className: "label" }, n.label), el("span", { className: "badge" })))),
    el("div", { className: "side-foot" },
      el("span", { id: "sb-who" }),
      el("span", { className: "fresh", id: "sb-fresh" })),
  );

  $("#topbar").replaceChildren(
    brand(el("div", { className: "host", id: "tb-host" })),
    el("span", { className: "fresh", id: "tb-fresh" }),
  );

  $("#tabbar").replaceChildren(...NAV.filter((n) => n.phone).map((n) =>
    el("a", { href: routeHash(n.key), dataset: { nav: n.key } },
      icon(n.icon, 22), el("span", {}, n.label), el("span", { className: "badge" }))));
}

function markNav() {
  const name = App.route?.name;
  const mark = (sel, current) => {
    for (const a of document.querySelectorAll(sel)) {
      if (a.dataset.nav === current) a.setAttribute("aria-current", "page");
      else a.removeAttribute("aria-current");
    }
  };
  mark("#sidebar [data-nav]", NAV_OF[name] || name);
  mark("#tabbar [data-nav]", PHONE_NAV_OF[name] || name);
}

// setChrome — рабочая оболочка или экран входа (без меню).
function setChrome(on) {
  document.body.classList.toggle("shell", on);
  if (!on) delete document.body.dataset.route;
}

function fillWho() {
  const me = App.me || {};
  const role = me.role === "viewer" ? "наблюдатель" : "оператор";
  $("#sb-host").textContent = me.instance || "";
  $("#tb-host").textContent = [me.instance, role].filter(Boolean).join(" · ");
  $("#sb-who").textContent = `${role[0].toUpperCase() + role.slice(1)}${me.token_name ? ` · токен «${me.token_name}»` : ""}`;
}

// updateFreshness — «обновлено N с назад»: зелёная точка, пока сервер отвечает.
function updateFreshness() {
  let text = "";
  if (App.offline) text = "нет связи с сервером";
  else if (App.freshAt) {
    const s = Math.round((Date.now() - App.freshAt) / 1000);
    text = s < 60 ? `обновлено ${s} с назад` : `обновлено ${Math.round(s / 60)} мин назад`;
  }
  for (const id of ["sb-fresh", "tb-fresh"]) {
    const node = document.getElementById(id);
    if (!node) continue;
    node.replaceChildren(dot(App.offline ? "danger" : "ok"), text);
    node.hidden = !text;
  }
}
setInterval(updateFreshness, 5000);

// setBadges — сколько баз требует внимания и сколько алертов не подтверждено.
function setBadges({ bases = 0, basesTone = "danger", alerts = 0, alertsTone = "gov" } = {}) {
  for (const a of document.querySelectorAll("[data-nav]")) {
    const badge = a.querySelector(".badge");
    if (!badge) continue;
    const [n, tone] = { bases: [bases, basesTone], alerts: [alerts, alertsTone] }[a.dataset.nav] || [0];
    badge.textContent = n ? String(n) : "";
    badge.className = `badge ${n ? tone : ""}`.trim();
    badge.hidden = !n;
  }
}

// badgesFrom — бейджи из уже загруженных баз и неподтверждённых алертов.
function badgesFrom(sources, unacked) {
  const states = sources.map(baseState);
  const danger = states.filter((s) => s.tone === "danger").length;
  const warn = states.filter((s) => s.tone === "warn").length;
  const gov = unacked.filter((a) => a.class === "GOVERNANCE").length;
  const loud = unacked.filter((a) => a.class !== "GOVERNANCE" && a.severity === "HIGH").length;
  setBadges({
    bases: danger + warn, basesTone: danger ? "danger" : "warn",
    alerts: gov + loud, alertsTone: gov ? "gov" : "danger",
  });
  App.badgesAt = Date.now();
}

// refreshBadges — подтянуть бейджи на экранах, которые сами базы не грузят.
async function refreshBadges() {
  if (Date.now() - (App.badgesAt || 0) < 20000) return;
  App.badgesAt = Date.now();
  try {
    const [sources, unacked] = await Promise.all([api("/sources"), api("/alerts?acked=false")]);
    badgesFrom(sources, unacked);
  } catch { /* бейдж подождёт, экран важнее */ }
}

// ── «Ещё» на телефоне: политики, хранилища, настройки, кто я ──────────────

function renderMore() {
  const me = App.me || {};
  const item = (iconName, title, sub, onclick) => el("button", { type: "button", className: "item tap", onclick },
    icon(iconName, 20), el("span", { className: "grow" }, el("span", { className: "item-title" }, title),
      sub ? el("span", { className: "item-sub" }, sub) : ""), icon("chevronRight", 18, "muted"));

  render(el("div", { className: "screen" },
    screenHead("Ещё"),
    el("div", { className: "list" },
      item("policy", "Политики", "когда снимать, каким способом, сколько хранить", () => go("policies")),
      item("folder", "Хранилища", "место, доступ, скорость", () => go("storage")),
      item("settings", "Настройки", "самобэкап, passphrase, токены доступа", () => go("settings")),
    ),
    overline("Этот вход"),
    el("div", { className: "list" },
      el("div", { className: "item" }, icon("key", 20), el("span", { className: "grow" },
        el("span", { className: "item-title" }, me.token_name || "токен"),
        el("span", { className: "item-sub" }, `${me.role === "viewer" ? "наблюдатель" : "оператор"} · ${me.instance || ""}`))),
      el("button", { type: "button", className: "item tap", onclick: signOut },
        icon("close", 20), el("span", { className: "grow item-title" }, "Выйти на этом устройстве")),
    ),
  ));
}

// signOut — забыть токен в этом браузере. Сервер ничего не помнит о входе:
// токен остаётся действующим, пока его не отзовут в настройках.
function signOut() {
  localStorage.removeItem("archikon_token");
  App.token = "";
  location.hash = "";
  location.reload();
}

function handleLoadError(e) {
  if (e.status === 401) { App.token = ""; localStorage.removeItem("archikon_token"); return renderGate(); }
  if (e.status === 423) return boot();
  render(el("div", { className: "screen" },
    emptyState(e.status === 0 ? "Сервер не отвечает" : "Не удалось загрузить", e.message, "error"),
    el("div", { className: "center-actions" }, button("Повторить", { onclick: () => reroute() })),
  ));
}

// ── Запуск ────────────────────────────────────────────────────────────────

async function boot() {
  // Несколько попыток: после разблокировки из LOCKED демон пересаживает API на
  // полный, и долю секунды адрес не отвечает; так же — при перезапуске службы.
  let state;
  for (let attempt = 0; !state; attempt++) {
    try {
      state = await api("/state");
    } catch {
      if (attempt >= 4) {
        return renderOffline();
      }
      await new Promise((r) => setTimeout(r, 700));
    }
  }
  App.mode = state.mode;

  if (App.mode === "RECOVERY") return renderRecovery();
  if (App.mode === "LOCKED") return renderGate();
  // NORMAL, но токена в этом браузере нет — данные всё равно не забрать.
  if (!App.token) return renderGate();

  try {
    App.me = await api("/me");
  } catch (e) {
    return handleLoadError(e);
  }
  buildChrome();
  fillWho();
  setChrome(true);
  App.badgesAt = 0;
  reroute();
}

if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js").catch(() => {});
}

boot();
