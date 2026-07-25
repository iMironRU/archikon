"use strict";
// Архикон — локальный PWA одного инстанса.
//
// Принципы (§13.1): показываем проекции, правим намерение; опасное — с явным
// подтверждением; один вопрос распознавания за раз; статус читается цветом.
// API — источник контракта (инв. 25), здесь только клиент.

const App = {
  token: localStorage.getItem("archikon_token") || "",
  mode: null,
  screen: "overview",
};

const $ = (sel, root = document) => root.querySelector(sel);
const el = (tag, props = {}, ...kids) => {
  const node = Object.assign(document.createElement(tag), props);
  for (const kid of kids) node.append(kid?.nodeType ? kid : document.createTextNode(kid ?? ""));
  return node;
};

function toast(text, bad = false) {
  const t = $("#toast");
  t.textContent = text;
  t.className = "show" + (bad ? " bad" : "");
  setTimeout(() => (t.className = ""), 2600);
}

// api оборачивает fetch: подставляет токен, разбирает ошибки в человеческий текст.
async function api(path, { method = "GET", body } = {}) {
  const headers = {};
  if (App.token) headers.Authorization = "Bearer " + App.token;
  if (body) headers["Content-Type"] = "application/json";

  const res = await fetch("/api/v1" + path, {
    method,
    headers,
    body: body ? JSON.stringify(body) : undefined,
  });

  if (res.status === 423) throw new ApiError("инстанс заблокирован", 423);
  if (res.status === 204) return null;

  let data = null;
  try { data = await res.json(); } catch { /* пустое тело */ }
  if (!res.ok) throw new ApiError(data?.error || `ошибка ${res.status}`, res.status);
  return data;
}

class ApiError extends Error {
  constructor(message, status) { super(message); this.status = status; }
}

// ── Загрузка состояния и маршрутизация ────────────────────────────────────

async function boot() {
  let state;
  try {
    state = await api("/state");
  } catch {
    render(gateError("Инстанс недоступен. Демон запущен?"));
    return;
  }
  App.mode = state.mode;

  if (App.mode === "RECOVERY") return renderRecovery();
  if (App.mode === "LOCKED") return renderGate();
  // NORMAL, но токена в этом браузере нет — данные всё равно не забрать.
  // Показываем гейт (там же вводится токен), а не мигаем пустой оболочкой.
  if (!App.token) return renderGate();

  // NORMAL: показываем оболочку и текущий экран.
  $("#topbar").hidden = false;
  $("#tabbar").hidden = false;
  $("#lock-btn").hidden = false;
  setBadge();
  showScreen(App.screen);
}

function setBadge() {
  const b = $("#mode-badge");
  b.textContent = App.mode;
  b.className = "badge" + (App.mode === "NORMAL" ? "" : " red");
}

function render(node) {
  const app = $("#app");
  app.replaceChildren(node);
}

$("#tabbar").addEventListener("click", (e) => {
  const btn = e.target.closest("button[data-screen]");
  if (btn) showScreen(btn.dataset.screen);
});

$("#lock-btn").addEventListener("click", () => {
  // «Выйти» — только локально забыть токен: passphrase инстанс не помнит,
  // повторный вход снова потребует разблокировки при перезапуске демона.
  location.reload();
});

function showScreen(name) {
  App.screen = name;
  for (const btn of document.querySelectorAll("#tabbar button")) {
    btn.classList.toggle("active", btn.dataset.screen === name);
  }
  ({
    overview: renderOverview,
    sources: renderSources,
    catalog: renderCatalog,
    policies: renderPolicies,
    alerts: renderAlerts,
  })[name]();
}

// ── LOCKED-гейт: одно поле passphrase (§13.3) ─────────────────────────────

function renderGate() {
  $("#topbar").hidden = true;
  $("#tabbar").hidden = true;

  const pass = el("input", { type: "password", placeholder: "passphrase", autofocus: true });
  const tokenField = el("input", {
    type: "password",
    placeholder: "токен доступа",
    value: App.token,
  });
  const err = el("div", { className: "err" });

  const submit = async () => {
    err.textContent = "";
    if (!pass.value) { err.textContent = "введите passphrase"; return; }
    App.token = tokenField.value.trim();
    localStorage.setItem("archikon_token", App.token);
    try {
      await api("/auth/unlock", { method: "POST", body: { passphrase: pass.value } });
      boot();
    } catch (e) {
      // Один текст на любую неудачу — как и на сервере, чтобы не помогать подбору.
      err.textContent = e.status === 401 ? "неверная passphrase" : e.message;
    }
  };

  const form = el("div", { className: "center stack" },
    el("h1", {}, "Архикон заблокирован"),
    el("p", { className: "muted" }, "Введите passphrase, чтобы развернуть ключи."),
    labeled("Passphrase", pass),
    labeled("Токен доступа (operator/viewer)", tokenField),
    el("button", { className: "primary", onclick: submit }, "Разблокировать"),
    err,
  );
  pass.addEventListener("keydown", (e) => e.key === "Enter" && submit());
  render(form);
}

function gateError(text) {
  return el("div", { className: "center stack" },
    el("h1", {}, "Архикон"),
    el("div", { className: "err" }, text),
    el("button", { className: "ghost", onclick: boot }, "Повторить"),
  );
}

// ── RECOVERY: мастер восстановления с нуля (§13.4) ────────────────────────

function renderRecovery() {
  $("#topbar").hidden = true;
  $("#tabbar").hidden = true;

  const pluginType = el("select", {}, el("option", { value: "local" }, "Папка (local)"));
  const path = el("input", { type: "text", placeholder: "путь к назначению самобэкапа" });
  const err = el("div", { className: "err" });
  const list = el("div", { className: "stack" });

  const bootstrap = async () => {
    err.textContent = "";
    try {
      const res = await api("/recovery/bootstrap", {
        method: "POST",
        body: { plugin_type: pluginType.value, endpoint: { path: path.value }, credentials: {} },
      });
      renderBackups(res.backups || []);
    } catch (e) { err.textContent = e.message; }
  };

  const renderBackups = (backups) => {
    list.replaceChildren();
    if (!backups.length) {
      list.append(el("div", { className: "empty" }, "Самобэкапы в этом назначении не найдены."));
      return;
    }
    list.append(el("h2", {}, "Выберите самобэкап"));
    for (const b of backups) {
      list.append(el("div", { className: "card tap", onclick: () => restore(b.Key) },
        el("div", { className: "title" }, new Date(b.CreatedAt).toLocaleString("ru")),
        el("div", { className: "sub" }, `${fmtBytes(b.SizeBytes)} · ключ ${b.MasterFP}`),
      ));
    }
  };

  const restore = async (key) => {
    const passphrase = prompt("Passphrase для расшифровки самобэкапа:");
    if (!passphrase) return;
    try {
      const res = await api("/recovery/restore", { method: "POST", body: { key, passphrase } });
      render(el("div", { className: "center stack" },
        el("h1", {}, "Состояние восстановлено"),
        el("p", { className: "muted" }, res.status),
      ));
    } catch (e) { toast(e.message, true); }
  };

  render(el("div", { className: "center stack" },
    el("h1", {}, "Восстановление инстанса"),
    el("p", { className: "muted" }, "Чистый инстанс. Укажите назначение, где лежит самобэкап — креды вводятся вручную, минуя шифрование."),
    labeled("Тип назначения", pluginType),
    labeled("Назначение", path),
    el("button", { className: "primary", onclick: bootstrap }, "Найти самобэкапы"),
    err,
    list,
  ));
}

// ── Обзор: красные первыми, сводка, ожидающие решения (§13.3) ─────────────

async function renderOverview() {
  render(el("div", {}, el("h1", {}, "Обзор"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const [sources, pending, alerts] = await Promise.all([
      api("/sources"),
      api("/sources/pending-decisions"),
      api("/alerts"),
    ]);

    const red = sources.filter((s) => ["LOST", "DISPLACED", "DEGRADED"].includes(s.status));
    const gov = alerts.filter((a) => a.class === "GOVERNANCE");

    const view = el("div", {}, el("h1", {}, "Обзор"));

    if (pending.count > 0) {
      view.append(el("div", { className: "card tap", onclick: () => showScreen("sources") },
        el("div", { className: "row" },
          el("span", { className: "count", style: "color:var(--warn)" }, String(pending.count)),
          el("span", { className: "grow" }, "ожидают решения о природе"),
          el("span", { className: "sub" }, "ответить →"),
        )));
    }

    // Красные базы первыми — их видно сразу (§13.3).
    view.append(el("h2", {}, "Требуют внимания"));
    if (red.length) {
      for (const s of red) view.append(sourceCard(s));
    } else {
      view.append(el("div", { className: "card muted" }, "Красных источников нет."));
    }

    view.append(el("h2", {}, "Сводка"));
    view.append(el("div", { className: "card" },
      summaryRow("Источников", sources.length),
      summaryRow("Под защитой", sources.filter((s) => s.policy_id).length),
      summaryRow("Governance-алертов", gov.length, gov.length ? "var(--gov)" : null),
    ));

    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

function summaryRow(label, value, color) {
  return el("div", { className: "row", style: "padding:4px 0" },
    el("span", { className: "grow muted" }, label),
    el("span", { className: "count", style: color ? `color:${color}` : "" }, String(value)),
  );
}

// ── Источники + карточки-вопросы распознавания ────────────────────────────

async function renderSources() {
  render(el("div", {}, el("h1", {}, "Источники"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const [sources, pending] = await Promise.all([
      api("/sources"),
      api("/sources/pending-decisions"),
    ]);

    const view = el("div", {}, el("h1", {}, "Источники"));

    // Один вопрос за раз (§13.1): показываем первый ожидающий как карточку.
    if (pending.count > 0) {
      view.append(recognitionCard(pending.items[0], pending.count));
    }

    if (!sources.length) {
      view.append(el("div", { className: "empty" }, "Источников пока нет. Их находит сканер."));
    }
    for (const s of sources) view.append(sourceCard(s));
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

function sourceCard(s) {
  return el("div", { className: "card" },
    el("div", { className: "row" },
      el("span", { className: "dot s-" + s.status }),
      el("div", { className: "grow" },
        el("div", { className: "title" }, s.name),
        el("div", { className: "sub" }, `${roleName(s.role)} · ${s.status} · ${s.coordinate}`),
      ),
    ),
  );
}

// recognitionCard — «База X похожа на защищаемую Y. Это копия?» (§13.3).
function recognitionCard(item, count) {
  const card = el("div", { className: "card" },
    el("div", { className: "row" },
      el("span", { className: "badge gov" }, count > 1 ? `вопрос 1 из ${count}` : "вопрос"),
    ),
    el("h2", { style: "margin:10px 0 4px;text-transform:none;color:var(--text)" },
      `«${item.SourceName}» похожа на копию`),
    el("div", { className: "sub" }, `координата ${item.Coordinate} · родословная как у ${item.LineageName || item.LineageID}`),
  );

  const decide = async (decision, extra = {}) => {
    try {
      await api(`/sources/${item.SourceID}/recognition`, {
        method: "POST",
        body: { decision, ...extra },
      });
      toast("Ответ запомнен");
      renderSources();
    } catch (e) { toast(e.message, true); }
  };

  card.append(el("div", { className: "stack", style: "margin-top:14px" },
    el("button", { className: "primary", onclick: () => adoptFlow(item, decide) }, "Усыновить как форк"),
    el("div", { className: "row", style: "gap:10px" },
      el("button", { className: "ghost grow", onclick: () => decide("KEEP_PARKED") }, "Оставить parked"),
      el("button", { className: "ghost grow", onclick: () => decide("REJECT_IGNORE") }, "Это копия, игнорировать"),
    ),
  ));
  return card;
}

// Усыновление делает копию самостоятельным источником — ей нужна политика.
async function adoptFlow(item, decide) {
  let policies = [];
  try { policies = (await api("/policies")).filter((p) => p.active); } catch { /* ниже */ }
  if (!policies.length) {
    toast("Сначала заведите политику на вкладке «Политики»", true);
    return;
  }
  const pick = policies[0];
  decide("ADOPT_AS_FORK", { active_policy_id: pick.id, active_policy_version: pick.version });
}

// ── Каталог + restore (§13.3): зелёные restorable, красное предупреждение ──

async function renderCatalog() {
  render(el("div", {}, el("h1", {}, "Каталог"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const points = await api("/catalog");
    const view = el("div", {}, el("h1", {}, "Каталог"));
    if (!points.length) {
      view.append(el("div", { className: "empty" }, "Точек восстановления пока нет."));
    }
    for (const p of points) view.append(pointCard(p));
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

function pointCard(p) {
  const restorable = p.restorable;
  return el("div", { className: "card" + (restorable ? " tap" : ""), onclick: restorable ? () => restoreDialog(p) : null },
    el("div", { className: "row" },
      el("span", { className: "dot " + (restorable ? "s-green" : "s-grey") }),
      el("div", { className: "grow" },
        el("div", { className: "title" }, shortKey(p.artifact_key)),
        el("div", { className: "sub" },
          `${p.class} · ${fmtBytes(p.size_bytes)} · ${p.trust_status}${restorable ? "" : " · не восстановима"}`),
      ),
      restorable ? el("span", { className: "sub" }, "restore →") : "",
    ),
  );
}

function restoreDialog(p) {
  const coord = el("input", { type: "text", placeholder: "srv:1433/база_копия" });
  const dbName = el("input", { type: "text", placeholder: "имя целевой базы" });
  const destructive = el("input", { type: "checkbox" });
  const err = el("div", { className: "err" });

  const warn = el("div", { className: "warn-box", hidden: true },
    "⚠ Destructive overwrite затрёт базу на целевой координате. Если там чужая линия — её точки осиротеют. Действие необратимо.");
  destructive.addEventListener("change", () => { warn.hidden = !destructive.checked; });

  const run = async () => {
    err.textContent = "";
    if (!coord.value || !dbName.value) { err.textContent = "укажите координату и имя базы"; return; }
    try {
      const res = await api("/restores", {
        method: "POST",
        body: {
          point_id: p.id,
          target_coordinate: coord.value,
          target_database: dbName.value,
          replacement_mode: destructive.checked ? "DESTRUCTIVE_OVERWRITE" : "SAFE_NEW_INSTANCE",
          idempotency_key: uuid(),
        },
      });
      toast(`Восстановление запущено: ${res.recognized_type}`);
      showScreen("catalog");
    } catch (e) {
      err.textContent = e.status === 412 ? "точка не восстановима (verify не пройден)" : e.message;
    }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("catalog") }, "← назад"),
    el("h1", {}, "Восстановление"),
    el("div", { className: "sub" }, shortKey(p.artifact_key)),
    labeled("Целевая координата", coord),
    labeled("Имя целевой базы", dbName),
    el("label", { className: "row", style: "gap:8px" }, destructive, el("span", {}, "Destructive overwrite")),
    warn,
    el("button", { className: "primary", onclick: run }, "Восстановить"),
    err,
  ));
}

// ── Политики: правим намерение (§13.1) ────────────────────────────────────

async function renderPolicies() {
  render(el("div", {}, el("h1", {}, "Политики"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const policies = await api("/policies");
    const view = el("div", {}, el("h1", {}, "Политики"));
    view.append(el("button", { className: "ghost", style: "margin-bottom:12px", onclick: newPolicyForm }, "+ Новая политика"));

    const active = policies.filter((p) => p.active);
    if (!active.length) view.append(el("div", { className: "empty" }, "Активных политик нет."));
    for (const p of active) {
      view.append(el("div", { className: "card" },
        el("div", { className: "title" }, `${p.name} · v${p.version}`),
        el("div", { className: "sub" }, `${p.method_class} · ${p.retention_preset} · ${p.cron_schedule} (${p.timezone})`),
      ));
    }
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

function newPolicyForm() {
  const name = el("input", { type: "text", value: "Классика" });
  const cron = el("input", { type: "text", value: "0 3 * * *" });
  const tz = el("input", { type: "text", value: "Asia/Yekaterinburg" });
  const preset = el("select", {},
    el("option", { value: "GFS_CLASSIC" }, "Классика GFS 7-4-12"),
    el("option", { value: "SIMPLE" }, "Простая 7"),
    el("option", { value: "LONG" }, "Долгая 14-8-24"),
  );
  const err = el("div", { className: "err" });

  const gfsByPreset = {
    GFS_CLASSIC: { daily: 7, weekly: 4, monthly: 12 },
    SIMPLE: { daily: 7, weekly: 0, monthly: 0 },
    LONG: { daily: 14, weekly: 8, monthly: 24 },
  };

  const save = async () => {
    err.textContent = "";
    try {
      await api("/policies", {
        method: "POST",
        body: {
          name: name.value,
          cron_schedule: cron.value,
          timezone: tz.value,
          method_class: "PHYSICAL",
          retention_preset: preset.value,
          retention_gfs: gfsByPreset[preset.value],
          verification_rules: { deep_verify_days: 7 },
          encryption_enabled: true,
          naming_template: "{base}_{date}_{time}_{short}",
          destinations: [],
          channels: [],
        },
      });
      toast("Политика создана");
      showScreen("policies");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("policies") }, "← назад"),
    el("h1", {}, "Новая политика"),
    labeled("Имя", name),
    labeled("Расписание (cron)", cron),
    labeled("Часовой пояс", tz),
    labeled("Retention", preset),
    el("button", { className: "primary", onclick: save }, "Создать"),
    err,
  ));
}

// ── Алерты: governance отделён визуально (§11, §13.3) ─────────────────────

async function renderAlerts() {
  render(el("div", {}, el("h1", {}, "Алерты"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const alerts = await api("/alerts");
    const view = el("div", {}, el("h1", {}, "Алерты"));
    if (!alerts.length) view.append(el("div", { className: "empty" }, "Алертов нет."));

    const gov = alerts.filter((a) => a.class === "GOVERNANCE");
    const rest = alerts.filter((a) => a.class !== "GOVERNANCE");

    if (gov.length) {
      view.append(el("h2", { style: "color:var(--gov)" }, "Governance"));
      for (const a of gov) view.append(alertCard(a, true));
    }
    if (rest.length) {
      view.append(el("h2", {}, "Операционные и инфо"));
      for (const a of rest) view.append(alertCard(a, false));
    }
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

function alertCard(a, gov) {
  const sev = { HIGH: "s-red", MEDIUM: "s-warn", LOW: "s-grey" }[a.severity] || "s-grey";
  return el("div", { className: "card" + (gov ? " gov-band" : "") },
    el("div", { className: "row" },
      el("span", { className: "dot " + sev }),
      el("div", { className: "grow" },
        el("div", { className: "title" }, alertTitle(a.type)),
        el("div", { className: "sub" }, `${a.class} · ${new Date(a.created_at).toLocaleString("ru")}`),
      ),
    ),
  );
}

// ── Мелочи ────────────────────────────────────────────────────────────────

function labeled(text, input) {
  const id = "f" + Math.random().toString(36).slice(2, 8);
  input.id = id;
  return el("div", {}, el("label", { htmlFor: id }, text), input);
}

function handleLoadError(e) {
  if (e.status === 401) { App.token = ""; localStorage.removeItem("archikon_token"); return renderGate(); }
  if (e.status === 423) return boot();
  render(gateError(e.message));
}

const roleName = (r) => ({ ORIGINAL: "оригинал", COPY: "копия", FORK: "форк" }[r] || r);
const alertTitle = (t) => ({
  BACKUP_FAILED: "Задача бэкапа упала",
  NO_BACKUP_FOR_DAYS: "Источник давно не бэкапился",
  PREFLIGHT_REFUSED: "Отказ pre-flight",
  VERIFY_REGRESSION: "Копия перестала быть восстановимой",
  INTEGRITY_FAILED: "Артефакт побился или пропал",
  COPY_DETECTED: "Обнаружена копия защищаемых данных",
  OVERWRITE_DETECTED: "Координату заняла чужая линия",
  FORK_CREATED: "Появилась копия данных",
  DESTRUCTIVE_RESTORE_DONE: "Выполнено destructive-восстановление",
  COORDINATE_DRIFT: "База переехала",
}[t] || t);

function fmtBytes(n) {
  if (!n) return "0 Б";
  const u = ["Б", "КБ", "МБ", "ГБ", "ТБ"];
  const i = Math.floor(Math.log(n) / Math.log(1024));
  return `${(n / 1024 ** i).toFixed(i ? 1 : 0)} ${u[i]}`;
}
const shortKey = (k) => k.split("/").pop();
const uuid = () => (crypto.randomUUID ? crypto.randomUUID()
  : "xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx".replace(/[xy]/g, (c) => {
      const r = (Math.random() * 16) | 0;
      return (c === "x" ? r : (r & 0x3) | 0x8).toString(16);
    }));

if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js").catch(() => {});
}

boot();
