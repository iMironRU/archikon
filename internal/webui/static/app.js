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

// grid — список карточек: на телефоне столбиком, на десктопе сеткой (styles.css).
const grid = (...kids) => el("div", { className: "grid" }, ...kids);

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
  // Несколько попыток: после разблокировки из LOCKED демон пересаживает API на
  // полный, и долю секунды адрес не отвечает; так же — при перезапуске службы.
  let state;
  for (let attempt = 0; !state; attempt++) {
    try {
      state = await api("/state");
    } catch {
      if (attempt >= 4) {
        render(gateError("Инстанс недоступен. Демон запущен?"));
        return;
      }
      await new Promise((r) => setTimeout(r, 700));
    }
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
  App.renders = (App.renders || 0) + 1;
}

// refreshWhile перерисовывает экран, пока что-то идёт (копия в очереди или в
// работе): ночью оператор не должен жать «обновить». Если за это время
// открыли форму или другой экран — не трогаем: перерисовка стёрла бы ввод.
let refreshTimer = null;
function refreshWhile(busy, screen) {
  clearTimeout(refreshTimer);
  if (!busy) return;
  const shown = App.renders;
  refreshTimer = setTimeout(() => {
    if (App.screen === screen && App.renders === shown && !document.hidden) showScreen(screen);
  }, 10000);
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
    settings: renderSettings,
  })[name]();
}

// ── LOCKED-гейт: одно поле passphrase (§13.3) ─────────────────────────────

function renderGate() {
  $("#topbar").hidden = true;
  $("#tabbar").hidden = true;

  // Инстанс работает, ключи развёрнуты — нужен только токен. Просить тут
  // passphrase и писать «заблокирован» — врать о режиме (§12.2).
  if (App.mode === "NORMAL") return renderTokenGate();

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

// renderTokenGate — вход в работающий инстанс: только токен доступа.
function renderTokenGate() {
  const tokenField = el("input", { type: "password", placeholder: "токен доступа", autofocus: true });
  const err = el("div", { className: "err" });

  const submit = async () => {
    err.textContent = "";
    const token = tokenField.value.trim();
    if (!token) { err.textContent = "введите токен"; return; }
    App.token = token;
    try {
      // Проверяем токен сразу: неверный не должен запоминаться в браузере.
      await api("/sources/pending-decisions");
      localStorage.setItem("archikon_token", token);
      boot();
    } catch (e) {
      App.token = "";
      err.textContent = e.status === 401 ? "неверный токен" : e.message;
    }
  };

  tokenField.addEventListener("keydown", (e) => e.key === "Enter" && submit());
  render(el("div", { className: "center stack" },
    el("h1", {}, "Вход в Архикон"),
    el("p", { className: "muted" }, "Инстанс работает. Введите токен доступа (operator или viewer)."),
    labeled("Токен доступа", tokenField),
    el("button", { className: "primary", onclick: submit }, "Войти"),
    err,
  ));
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
    const [sources, pending, alerts, tasks, policies] = await Promise.all([
      api("/sources"),
      api("/sources/pending-decisions"),
      api("/alerts"),
      api("/tasks?limit=8"),
      api("/policies"),
    ]);

    const red = sources.filter((s) => ["LOST", "DISPLACED", "DEGRADED"].includes(s.status));
    const gov = alerts.filter((a) => a.class === "GOVERNANCE");
    const queued = sources.filter((s) => s.queued && s.last_task?.status !== "RUNNING");

    const view = el("div", {}, el("h1", {}, "Обзор"));

    // Сводка — плитками: на телефоне 2×2, на десктопе строкой. Вопросы о
    // природе и governance подсвечены — их надо разобрать, а не просто знать.
    view.append(el("div", { className: "tiles" },
      tile(sources.length, "источников", { onclick: () => showScreen("sources") }),
      tile(sources.filter((s) => s.policy_id).length, "под защитой", { onclick: () => showScreen("sources") }),
      tile(pending.count, pending.count ? "ждут решения о природе — ответить →" : "вопросов о природе нет", {
        color: pending.count ? "var(--warn)" : null, attention: pending.count > 0, onclick: () => showScreen("sources"),
      }),
      tile(gov.length, "governance-алертов", {
        color: gov.length ? "var(--gov)" : null, onclick: () => showScreen("alerts"),
      }),
    ));

    // Красные базы первыми — их видно сразу (§13.3).
    const attention = el("section", {}, el("h2", {}, "Требуют внимания"));
    if (red.length) {
      for (const s of red) attention.append(sourceCard(s, policies));
    } else {
      attention.append(el("div", { className: "card muted" }, "Красных источников нет."));
    }

    // Что идёт и чем кончилось (v1.9): первое, что нужно в 2 ночи.
    const work = el("section", {}, el("h2", {}, "Задачи"));
    if (!tasks.length && !queued.length) {
      work.append(el("div", { className: "card muted" }, "Задач ещё не было."));
    }
    for (const s of queued) {
      work.append(el("div", { className: "card" }, el("div", { className: "row" },
        el("span", { className: "dot s-grey" }),
        el("div", { className: "grow" },
          el("div", { className: "title" }, s.name),
          el("div", { className: "sub" }, "копия по требованию ждёт своей очереди")))));
    }
    for (const t of tasks) work.append(taskCard(t, true));

    view.append(el("div", { className: "columns" }, attention, work));
    render(view);
    refreshWhile(queued.length > 0 || tasks.some((t) => t.status === "RUNNING"), "overview");
  } catch (e) {
    handleLoadError(e);
  }
}

// tile — плитка сводки: число крупно, подпись мелко.
function tile(value, label, { color, attention, onclick } = {}) {
  return el("div", { className: "card tile" + (onclick ? " tap" : "") + (attention ? " attention" : ""), onclick },
    el("div", { className: "count", style: color ? `color:${color}` : "" }, String(value)),
    el("div", { className: "sub" }, label),
  );
}

// ── Источники + карточки-вопросы распознавания ────────────────────────────

async function renderSources() {
  render(el("div", {}, el("h1", {}, "Источники"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const [sources, pending, policies] = await Promise.all([
      api("/sources"),
      api("/sources/pending-decisions"),
      api("/policies"),
    ]);

    const view = el("div", {}, el("h1", {}, "Источники"));

    // Один вопрос за раз (§13.1): показываем первый ожидающий как карточку.
    if (pending.count > 0) {
      view.append(recognitionCard(pending.items[0], pending.count));
    }

    if (!sources.length) {
      view.append(el("div", { className: "empty" }, "Источников пока нет. Их находит сканер."));
    }
    view.append(grid(...sources.map((s) => sourceCard(s, policies))));
    render(view);
    refreshWhile(sources.some((s) => s.queued || s.last_task?.status === "RUNNING"), "sources");
  } catch (e) {
    handleLoadError(e);
  }
}

function sourceCard(s, policies = []) {
  const policy = policies.find((p) => p.id === s.policy_id && p.version === s.policy_version);
  const protectedLine = s.policy_id
    ? el("div", { className: "sub" }, `под защитой: ${policy ? `${policy.name} v${policy.version}` : s.policy_id}`)
    : "";

  // Копию под защиту берут только усыновлением (инв. 12) — кнопки у неё нет,
  // вопрос о ней задаёт карточка распознавания.
  const canProtect = !s.policy_id && s.role !== "COPY" && !["PARKED", "IGNORED"].includes(s.status);
  let action = "";
  if (canProtect) {
    action = el("button", { className: "ghost", onclick: () => protectForm(s) }, "Взять под защиту");
  } else if (s.policy_id) {
    action = el("button", { className: "link", onclick: () => unprotect(s) }, "снять с защиты");
  }

  // Клиент-серверной базе нужны учётка бэкапа (мастер §14) и, если SQL Server
  // на другой машине, staging. Учётку API не показывает — только факт.
  let dbLine = "", dbActions = "";
  if (s.type === "CLIENT_SERVER" && s.engine === "MSSQL") {
    const staging = s.method_settings?.staging;
    dbLine = el("div", { className: "sub" },
      `учётка бэкапа: ${s.has_credentials ? "задана" : "НЕ задана"} · staging: ${staging ? staging.local_path : "по умолчанию (SQL Server на этой машине)"}`);
    dbActions = el("div", { className: "row", style: "gap:10px;margin-top:8px" },
      el("button", { className: "link", onclick: () => credentialsForm(s) }, "учётка бэкапа"),
      el("button", { className: "link", onclick: () => stagingForm(s) }, "staging"),
    );
  } else if (s.type === "CLIENT_SERVER" && s.engine === "POSTGRESQL") {
    const binDir = s.method_settings?.pg_bin_dir;
    dbLine = el("div", { className: "sub" },
      `учётка бэкапа: ${s.has_credentials ? "задана" : "НЕ задана"} · утилиты: ${binDir || "из PATH"}`);
    dbActions = el("div", { className: "row", style: "gap:10px;margin-top:8px" },
      el("button", { className: "link", onclick: () => credentialsForm(s) }, "учётка бэкапа"),
      el("button", { className: "link", onclick: () => pgToolsForm(s) }, "утилиты PostgreSQL"),
    );
  }

  // «Снять сейчас» — у источника под защитой и в статусе OK (v1.9); пока
  // копия в очереди или идёт, второй раз не предлагаем.
  const busy = s.queued || s.last_task?.status === "RUNNING";
  const runActions = [];
  if (s.policy_id && s.status === "OK" && !busy) {
    runActions.push(el("button", { className: "link", onclick: () => backupNow(s) }, "снять сейчас"));
  }
  if (s.last_task) {
    runActions.push(el("button", { className: "link", onclick: () => renderHistory(s) }, "история задач"));
  }

  return el("div", { className: "card" },
    el("div", { className: "row" },
      el("span", { className: "dot s-" + s.status }),
      el("div", { className: "grow" },
        el("div", { className: "title" }, s.name),
        el("div", { className: "sub" }, `${roleName(s.role)} · ${kindName(s)} · ${s.status} · ${s.coordinate}`),
        protectedLine,
        ...activityLines(s),
        dbLine,
      ),
    ),
    dbActions,
    runActions.length ? el("div", { className: "row", style: "gap:10px;margin-top:8px" }, ...runActions) : "",
    action ? el("div", { style: "margin-top:10px" }, action) : "",
  );
}

// activityLines — что происходит с источником: идёт ли копия, когда была
// последняя удачная, когда следующая и чем кончилась последняя задача.
function activityLines(s) {
  const lines = [];
  const last = s.last_task;
  if (last?.status === "RUNNING") {
    lines.push(el("div", { className: "sub", style: "color:var(--warn)" },
      `идёт копия · ${progressText(last.progress) || "начата " + fmtWhen(last.started_at)}`));
  } else if (s.queued) {
    lines.push(el("div", { className: "sub", style: "color:var(--warn)" }, "копия по требованию ждёт своей очереди"));
  }

  const parts = [];
  if (s.last_success_at) parts.push(`последняя копия ${fmtAgo(s.last_success_at)}`);
  else if (s.policy_id) parts.push("копий ещё не было");
  if (s.next_run_at) {
    parts.push(new Date(s.next_run_at) <= new Date()
      ? "следующая — на ближайшем тике"
      : `следующая ${fmtWhen(s.next_run_at)}`);
  }
  if (parts.length) lines.push(el("div", { className: "sub" }, parts.join(" · ")));

  if (last?.status === "FAILED") {
    lines.push(el("div", { className: "sub", style: "color:var(--danger)" },
      `последняя задача упала ${fmtAgo(last.ended_at || last.started_at)}: ${last.error || "без причины"}`));
  }
  return lines;
}

async function backupNow(s) {
  try {
    await api(`/sources/${s.native_id}/backup`, { method: "POST" });
    toast("Копия поставлена в очередь");
  } catch (e) {
    toast(e.message, true);
  }
  showScreen(App.screen);
}

// renderHistory — история задач источника: что упало и почему, сколько шло,
// какую точку оставило.
async function renderHistory(s) {
  const back = el("button", { className: "link", onclick: () => showScreen(App.screen) }, "← назад");
  render(el("div", {}, back, el("h1", {}, "История задач"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const tasks = await api(`/tasks?source_id=${encodeURIComponent(s.native_id)}&limit=100`);
    const view = el("div", {}, back, el("h1", {}, "История задач"),
      el("div", { className: "sub", style: "margin-bottom:12px" }, `${s.name} · ${s.coordinate}`));
    if (!tasks.length) view.append(el("div", { className: "empty" }, "Задач ещё не было."));
    view.append(el("div", { className: "list" }, ...tasks.map((t) => taskCard(t, false))));
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

// taskCard — одна задача бэкапа. withSource — показывать имя базы (обзор).
function taskCard(t, withSource) {
  const dot = { RUNNING: "s-warn", SUCCESS: "s-green", FAILED: "s-red" }[t.status] || "s-grey";
  const verb = { RUNNING: "идёт", SUCCESS: "снята", FAILED: "упала" }[t.status] || t.status;
  const took = t.ended_at ? ` · ${fmtDuration(new Date(t.ended_at) - new Date(t.started_at))}` : "";
  const what = t.status === "SUCCESS" && t.size_bytes ? ` · ${fmtBytes(t.size_bytes)}`
    : t.status === "RUNNING" && t.progress ? ` · ${progressText(t.progress)}` : "";
  return el("div", { className: "card" },
    el("div", { className: "row" },
      el("span", { className: "dot " + dot }),
      el("div", { className: "grow" },
        el("div", { className: "title" }, withSource ? (t.source_name || t.source_id) : `Копия ${verb}`),
        el("div", { className: "sub" },
          `${withSource ? `копия ${verb} · ` : ""}${fmtWhen(t.started_at)}${took}${what}`),
        t.error ? el("div", { className: "sub", style: "color:var(--danger)" }, t.error) : "",
        t.artifact_key ? el("div", { className: "sub" }, shortKey(t.artifact_key)) : "",
      ),
    ),
  );
}

// credentialsForm — отдельная учётка СУБД с правом бэкапа. Пароль уходит в
// секреты под мастер-ключ и обратно не показывается.
function credentialsForm(s) {
  const user = el("input", { type: "text", placeholder: "archikon_backup", autocomplete: "off" });
  const password = el("input", { type: "password", autocomplete: "new-password" });
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    if (!user.value) { err.textContent = "укажите логин"; return; }
    try {
      await api(`/sources/${s.native_id}/credentials`, {
        method: "PUT", body: { user: user.value, password: password.value },
      });
      toast("Учётка сохранена");
      showScreen("sources");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("sources") }, "← назад"),
    el("h1", {}, "Учётка бэкапа СУБД"),
    el("div", { className: "sub" }, `${s.name} · ${s.coordinate}`),
    el("div", { className: "sub" },
      s.engine === "POSTGRESQL"
        ? "Отдельная роль PostgreSQL, не 1С-овская: pg_read_all_data для копии, CREATEDB — для восстановления."
        : "Отдельный логин SQL Server, не 1С-овский: db_backupoperator в базе, для проверки и восстановления — dbcreator."),
    labeled("Логин", user),
    labeled("Пароль", password),
    el("button", { className: "primary", onclick: save }, "Сохранить"),
    err,
  ));
}

// pgToolsForm — где на машине Архикона лежат pg_dump/pg_restore. Версия
// утилит должна быть не младше сервера — это проверит probe.
function pgToolsForm(s) {
  const binDir = el("input", { type: "text", placeholder: "C:\\.dev\\.tools\\postgres\\bin",
    value: s.method_settings?.pg_bin_dir || "" });
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    try {
      await api(`/sources/${s.native_id}/method-settings`, {
        method: "PUT", body: binDir.value ? { pg_bin_dir: binDir.value } : {},
      });
      toast("Настройки сохранены");
      showScreen("sources");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("sources") }, "← назад"),
    el("h1", {}, "Утилиты PostgreSQL"),
    el("div", { className: "sub" }, `${s.name} · ${s.coordinate}`),
    el("div", { className: "sub" }, "Каталог bin с pg_dump и pg_restore. Пусто — ищутся в PATH."),
    labeled("Каталог утилит", binDir),
    el("button", { className: "primary", onclick: save }, "Сохранить"),
    err,
  ));
}

// stagingForm — куда SQL Server кладёт копию и как это место видит Архикон.
// Для SQL Server на этой же машине оставьте пустым: возьмётся каталог бэкапов
// экземпляра.
function stagingForm(s) {
  const current = s.method_settings || {};
  const sqlPath = el("input", { type: "text", placeholder: "D:\\Backup", value: current.staging?.sql_server_path || "" });
  const localPath = el("input", { type: "text", placeholder: "\\\\SRV-SQL\\Backup", value: current.staging?.local_path || "" });
  const compression = el("input", { type: "checkbox", checked: !!current.compression });
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    const body = {};
    if (sqlPath.value || localPath.value) {
      body.staging = { sql_server_path: sqlPath.value, local_path: localPath.value };
    }
    if (compression.checked) body.compression = true;
    try {
      await api(`/sources/${s.native_id}/method-settings`, { method: "PUT", body });
      toast("Настройки сохранены");
      showScreen("sources");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("sources") }, "← назад"),
    el("h1", {}, "Staging копии"),
    el("div", { className: "sub" }, `${s.name} · ${s.coordinate}`),
    el("div", { className: "sub" },
      "BACKUP DATABASE пишет файл на машине SQL Server. Если она — эта же, оставьте поля пустыми: возьмётся каталог бэкапов экземпляра."),
    labeled("Путь на стороне SQL Server", sqlPath),
    labeled("Тот же каталог глазами Архикона", localPath),
    el("label", { className: "row", style: "gap:8px" }, compression, el("span", {}, "Сжимать копию (не в Express)")),
    el("button", { className: "primary", onclick: save }, "Сохранить"),
    err,
  ));
}

// protectForm — назначить источнику политику. Несбыточную комбинацию (класс
// метода не подходит базе, у политики нет назначений) отвергает API с
// причиной — здесь её просто показываем (§8.5).
async function protectForm(s) {
  let policies = [];
  try { policies = (await api("/policies")).filter((p) => p.active); } catch (e) { return handleLoadError(e); }
  if (!policies.length) {
    toast("Сначала заведите политику на вкладке «Политики»", true);
    return;
  }
  const pick = policyPicker(policies, s.engine);
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    const [id, version] = pick.value.split("|");
    try {
      const res = await api(`/sources/${s.native_id}/protection`, {
        method: "PUT",
        body: { policy_id: id, policy_version: Number(version) },
      });
      toast(`Под защитой, метод ${res.method}`);
      showScreen("sources");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("sources") }, "← назад"),
    el("h1", {}, "Взять под защиту"),
    el("div", { className: "sub" }, `${s.name} · ${s.coordinate}`),
    labeled("Политика", pick),
    el("button", { className: "primary", onclick: save }, "Назначить"),
    err,
  ));
}

// policyPicker — выбор действующей версии политики. Подходящий движку класс
// метода — первым: файловую базу берёт снимок, MS SQL — BACKUP DATABASE,
// PostgreSQL — pg_dump. Неподходящие видны, но назначить их не даст API (§8.5).
function policyPicker(policies, engine, { noneLabel } = {}) {
  const fitting = { NONE: "SNAPSHOT", MSSQL: "PHYSICAL", POSTGRESQL: "LOGICAL" }[engine] || "";
  const sorted = [...policies].sort((a, b) => (b.method_class === fitting) - (a.method_class === fitting));
  const options = sorted.map((p) => el("option", { value: `${p.id}|${p.version}` },
    `${p.name} v${p.version} · ${methodTitle(p.method_class)}${p.method_class === fitting ? "" : " (не для этой базы)"}`));
  if (noneLabel) options.push(el("option", { value: "" }, noneLabel));
  return el("select", {}, ...options);
}

async function unprotect(s) {
  if (!confirm(`Снять «${s.name}» с защиты? Новых копий не будет; снятые точки доживут по своему расписанию.`)) return;
  try {
    await api(`/sources/${s.native_id}/protection`, { method: "DELETE" });
    toast("Снято с защиты");
    renderSources();
  } catch (e) { toast(e.message, true); }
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

  const decide = async (decision) => {
    try {
      await api(`/sources/${item.SourceID}/recognition`, { method: "POST", body: { decision } });
      toast("Ответ запомнен");
      renderSources();
    } catch (e) { toast(e.message, true); }
  };

  card.append(el("div", { className: "stack", style: "margin-top:14px" },
    el("button", { className: "primary", onclick: () => adoptForm(item) }, "Усыновить как форк"),
    el("div", { className: "row", style: "gap:10px" },
      el("button", { className: "ghost grow", onclick: () => decide("KEEP_PARKED") }, "Оставить parked"),
      el("button", { className: "ghost grow", onclick: () => decide("REJECT_IGNORE") }, "Это копия, игнорировать"),
    ),
  ));
  return card;
}

// adoptForm — усыновление делает копию самостоятельным источником (инв. 12).
// Политику оператор выбирает сам: молча подставить первую попавшуюся значило
// бы поставить базу под чужое расписание и метод. Можно и без политики —
// тогда форк берут под защиту позже, как любой источник.
async function adoptForm(item) {
  let policies = [], source;
  try {
    const [all, sources] = await Promise.all([api("/policies"), api("/sources")]);
    policies = all.filter((p) => p.active);
    source = sources.find((s) => s.native_id === item.SourceID);
  } catch (e) { return handleLoadError(e); }

  const pick = policyPicker(policies, source?.engine, { noneLabel: "— не ставить под защиту сейчас —" });
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    const body = { decision: "ADOPT_AS_FORK" };
    if (pick.value) {
      const [id, version] = pick.value.split("|");
      body.active_policy_id = id;
      body.active_policy_version = Number(version);
    }
    try {
      const res = await api(`/sources/${item.SourceID}/recognition`, { method: "POST", body });
      toast(res.method ? `Усыновлена, под защитой, метод ${res.method}` : "Усыновлена без защиты");
      showScreen("sources");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("sources") }, "← назад"),
    el("h1", {}, "Усыновить как форк"),
    el("div", { className: "sub" }, `${item.SourceName} · ${item.Coordinate}`),
    el("div", { className: "sub" },
      "База станет самостоятельной линией: её копии больше не считаются копиями оригинала. Решение запоминается."),
    labeled("Политика", pick),
    el("button", { className: "primary", onclick: save }, "Усыновить"),
    err,
  ));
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
    view.append(grid(...points.map(pointCard)));
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

function pointCard(p) {
  const restorable = p.restorable;
  // «Проверить сейчас» (v1.9) — у живой точки: подтвердить свежую, не дожидаясь
  // прохода по расписанию, или перепроверить перед восстановлением.
  const verify = p.artifact_state === "ALIVE"
    ? el("button", { className: "link", onclick: (e) => { e.stopPropagation(); verifyNow(p); } }, "проверить сейчас")
    : "";
  return el("div", { className: "card" + (restorable ? " tap" : ""), onclick: restorable ? () => restoreDialog(p) : null },
    el("div", { className: "row" },
      el("span", { className: "dot " + (restorable ? "s-green" : "s-grey") }),
      el("div", { className: "grow" },
        el("div", { className: "title" }, shortKey(p.artifact_key)),
        el("div", { className: "sub" },
          `${p.class} · ${fmtBytes(p.size_bytes)} · ${p.trust_status}${restorable ? "" : " · не восстановима"}`),
        el("div", { className: "sub" },
          p.last_deep_verify_at ? `проверена восстановлением ${fmtAgo(p.last_deep_verify_at)}` : "восстановлением не проверялась"),
        verify ? el("div", { style: "margin-top:6px" }, verify) : "",
      ),
      restorable ? el("span", { className: "sub" }, "restore →") : "",
    ),
  );
}

async function verifyNow(p) {
  try {
    await api(`/points/${p.id}/verify`, { method: "POST" });
    toast("Проверка поставлена в очередь — итог появится в каталоге");
  } catch (e) {
    toast(e.message, true);
  }
}

function restoreDialog(p) {
  // Файловая база восстанавливается в каталог: координата — это он же, её
  // нормализует сервер (инв. 11). Клиент-серверная — новой базой на том же
  // сервере СУБД, что у источника.
  const fileBased = p.class === "SNAPSHOT";
  const dbName = el("input", { type: "text",
    placeholder: fileBased ? "D:\\Bases\\Бухгалтерия_копия" : "имя целевой базы" });
  const destructive = el("input", { type: "checkbox" });
  const err = el("div", { className: "err" });

  const warn = el("div", { className: "warn-box", hidden: true },
    "⚠ Destructive overwrite затрёт базу на целевой координате. Если там чужая линия — её точки осиротеют. Действие необратимо.");
  destructive.addEventListener("change", () => { warn.hidden = !destructive.checked; });

  const run = async () => {
    err.textContent = "";
    if (!dbName.value) {
      err.textContent = fileBased ? "укажите каталог восстановления" : "укажите имя новой базы";
      return;
    }
    try {
      const res = await api("/restores", {
        method: "POST",
        body: {
          point_id: p.id,
          // Координату цели нормализует сервер (инв. 11): у файловой — каталог,
          // у клиент-серверной — тот же сервер СУБД, что у источника.
          target_database: dbName.value,
          replacement_mode: destructive.checked ? "DESTRUCTIVE_OVERWRITE" : "SAFE_NEW_INSTANCE",
          idempotency_key: uuid(),
        },
      });
      // Восстановление идёт в фоне (v1.12): показываем ход, пока не закончится.
      restoreProgress(res.restore_id, p);
    } catch (e) {
      err.textContent = e.status === 412 ? "точка не восстановима (verify не пройден)" : e.message;
    }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("catalog") }, "← назад"),
    el("h1", {}, "Восстановление"),
    el("div", { className: "sub" }, shortKey(p.artifact_key)),
    labeled(fileBased ? "Каталог восстановления" : "Имя базы на том же сервере СУБД", dbName),
    el("label", { className: "row", style: "gap:8px" }, destructive, el("span", {}, "Destructive overwrite")),
    warn,
    el("button", { className: "primary", onclick: run }, "Восстановить"),
    err,
  ));
}

// restoreProgress — ход фонового восстановления и итог (v1.12). Опрашивает
// документ, пока он «идёт»; уйти с экрана можно — восстановление не прервётся.
const RESTORE_TYPES = {
  ROLLBACK: "откат базы к копии", RENAME: "новая база рядом", FORK: "самостоятельная копия",
  OVERWRITE: "перезапись чужой базы",
};
function restoreProgress(id, p) {
  const status = el("div", { className: "sub" }, "запускается…");
  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("catalog") }, "← к каталогу"),
    el("h1", {}, "Восстановление"),
    el("div", { className: "sub" }, shortKey(p.artifact_key)),
    status,
    el("div", { className: "sub" }, "Можно уйти с экрана — восстановление идёт на сервере."),
  ));
  const shown = App.renders;
  const tick = async () => {
    if (App.renders !== shown) return; // ушли на другой экран
    try {
      const r = await api(`/restores/${id}`);
      if (r.status === "RUNNING") {
        status.textContent = `идёт · ${progressText(r.progress) || "запускается"}`;
        setTimeout(tick, 2000);
      } else if (r.status === "SUCCESS") {
        status.style.color = "var(--ok)";
        status.textContent = `готово: ${RESTORE_TYPES[r.recognized_type] || r.recognized_type || "восстановлено"}` +
          (r.error ? ` (${r.error})` : "");
      } else {
        status.style.color = "var(--danger)";
        status.textContent = `не удалось: ${r.error || "без причины"}`;
      }
    } catch (e) {
      status.textContent = `не узнать ход: ${e.message} — повторю`;
      setTimeout(tick, 4000);
    }
  };
  tick();
}

// progressText — ход задачи словами: фаза, процент, сколько примерно осталось.
const PHASES = {
  copy: "копирование", produce: "СУБД снимает копию", upload: "заливка в хранилище",
  fetch: "чтение копии", apply: "СУБД применяет копию", restore: "восстановление",
};
function progressText(pr) {
  if (!pr) return "";
  const parts = [PHASES[pr.phase] || pr.phase];
  if (pr.percent != null) parts.push(`${pr.percent}%`);
  else if (pr.done_bytes) parts.push(fmtBytes(pr.done_bytes));
  if (pr.eta_seconds != null) parts.push(`осталось ~${fmtDuration(pr.eta_seconds * 1000)}`);
  return parts.join(" · ");
}

// ── Политики: правим намерение (§13.1) ────────────────────────────────────

async function renderPolicies() {
  render(el("div", {}, el("h1", {}, "Политики"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const [policies, destinations] = await Promise.all([api("/policies"), api("/destinations")]);
    const view = el("div", {}, el("h1", {}, "Политики"));
    view.append(el("button", { className: "ghost", style: "margin-bottom:12px", onclick: () => policyForm() }, "+ Новая политика"));

    const destName = (id) => destinations.find((d) => d.id === id)?.name || id;
    const active = policies.filter((p) => p.active);
    if (!active.length) view.append(el("div", { className: "empty" }, "Активных политик нет."));
    const policyCards = grid();
    for (const p of active) {
      const dests = (p.destinations || []).map(destName).join(", ") || "нет назначений";
      const actions = [el("button", { className: "link", onclick: () => policyForm(p) }, "новая версия")];
      if (p.version > 1) {
        actions.push(el("button", { className: "link", onclick: () => renderPolicyVersions(p.id) }, `история версий (${p.version})`));
      }
      policyCards.append(el("div", { className: "card" },
        el("div", { className: "title" }, `${p.name} · v${p.version}`),
        el("div", { className: "sub" }, `${methodTitle(p.method_class)} · ${retentionTitle(p)} · ${p.cron_schedule} (${p.timezone})`),
        el("div", { className: "sub" }, `→ ${dests} · источников: ${p.sources_count}`),
        el("div", { className: "row", style: "gap:10px;margin-top:8px" }, ...actions),
      ));
    }

    view.append(policyCards);

    // Назначения — куда класть копии. Политика на них ссылается, не владеет.
    view.append(el("h1", { style: "margin-top:24px" }, "Назначения"));
    view.append(el("div", { className: "row", style: "gap:10px;margin-bottom:12px" },
      el("button", { className: "ghost", onclick: newFolderDestinationForm }, "+ Папка"),
      el("button", { className: "ghost", onclick: newS3DestinationForm }, "+ S3"),
    ));
    if (!destinations.length) view.append(el("div", { className: "empty" }, "Назначений нет — копиям некуда ложиться."));
    const destCards = grid();
    for (const d of destinations) {
      destCards.append(el("div", { className: "card" },
        el("div", { className: "title" }, d.name),
        el("div", { className: "sub" }, `${d.plugin_type} · ${d.endpoint?.path || (d.endpoint?.bucket ? `${d.endpoint.endpoint} · бакет ${d.endpoint.bucket}${d.endpoint.prefix ? "/" + d.endpoint.prefix : ""}` : JSON.stringify(d.endpoint))}`),
        speedSummary(d),
        el("button", { className: "link", style: "margin-top:6px", onclick: () => throttleForm(d) }, "скорость"),
      ));
    }
    view.append(destCards);
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

// Схемы пресетов фиксированы: для них сервер берёт пресет, а не числа (§10.3).
const GFS_PRESETS = {
  SIMPLE: { daily: 7, weekly: 0, monthly: 0 },
  GFS_CLASSIC: { daily: 7, weekly: 4, monthly: 12 },
  LONG: { daily: 14, weekly: 8, monthly: 24 },
};
const PRESET_NAMES = { SIMPLE: "Простая", GFS_CLASSIC: "Классика GFS", LONG: "Долгая", CUSTOM: "Своя" };

function retentionTitle(p) {
  const g = GFS_PRESETS[p.retention_preset] || p.retention_gfs || {};
  return `${PRESET_NAMES[p.retention_preset] || p.retention_preset} ${g.daily ?? 0}-${g.weekly ?? 0}-${g.monthly ?? 0}`;
}

// policyForm — новая политика или новая версия существующей (current).
//
// Версия forward-only: прежняя остаётся в истории, источники политики
// переходят на новую, а снятые точки доживают по своей схеме (мастер §10.4).
// Последствия показываем ДО сохранения — иначе интерфейс говорит одно, а
// поведение другое.
async function policyForm(current) {
  let destinations = [];
  try { destinations = await api("/destinations"); } catch (e) { return handleLoadError(e); }

  const name = el("input", { type: "text", value: current?.name || "Классика" });
  const cron = el("input", { type: "text", value: current?.cron_schedule || "0 3 * * *" });
  const tz = el("input", { type: "text", value: current?.timezone || Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC" });
  const preset = el("select", {},
    ...["GFS_CLASSIC", "SIMPLE", "LONG"].map((k) => {
      const g = GFS_PRESETS[k];
      return el("option", { value: k }, `${PRESET_NAMES[k]} ${g.daily}-${g.weekly}-${g.monthly}`);
    }),
    el("option", { value: "CUSTOM" }, "Своя схема"),
  );
  preset.value = current?.retention_preset || "GFS_CLASSIC";

  // Своя схема: дневных / недельных / месячных копий в окне хранения.
  const g0 = current?.retention_preset === "CUSTOM" ? current.retention_gfs : GFS_PRESETS.GFS_CLASSIC;
  const num = (v) => el("input", { type: "number", min: "0", value: String(v ?? 0), style: "width:80px" });
  const daily = num(g0.daily), weekly = num(g0.weekly), monthly = num(g0.monthly);
  const custom = el("div", { className: "row", style: "gap:10px" },
    labeled("Дневных", daily), labeled("Недельных", weekly), labeled("Месячных", monthly));
  const syncCustom = () => { custom.hidden = preset.value !== "CUSTOM"; };
  preset.addEventListener("change", syncCustom);
  syncCustom();

  // Класс метода — концепция политики (инв. 16); реализацию под базу подберёт
  // ядро. Несовместимую пару «класс × база» API отвергнет — с именами баз.
  const methodClass = el("select", {},
    ...["SNAPSHOT", "PHYSICAL", "LOGICAL"].map((c) => el("option", { value: c }, methodTitle(c))));
  methodClass.value = current?.method_class || "SNAPSHOT";
  const dest = el("select", {}, ...destinations.map((d) => el("option", { value: d.id }, `${d.name} (${d.plugin_type})`)));
  if (current?.destinations?.length) dest.value = current.destinations[0];
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    if (!dest.value) { err.textContent = "сначала заведите назначение — копиям некуда ложиться"; return; }
    const gfs = preset.value === "CUSTOM"
      ? { daily: Number(daily.value), weekly: Number(weekly.value), monthly: Number(monthly.value) }
      : GFS_PRESETS[preset.value];
    const body = {
      name: name.value,
      cron_schedule: cron.value,
      timezone: tz.value,
      method_class: methodClass.value,
      retention_preset: preset.value,
      retention_gfs: gfs,
      // Чего форма не показывает, переносится из текущей версии как было:
      // шифрование выключается только осознанно (§12.1), не правкой расписания.
      verification_rules: current?.verification_rules || { deep_verify_days: 7 },
      encryption_enabled: current ? current.encryption_enabled : true,
      naming_template: current?.naming_template || "{base}_{date}_{time}_{short}",
      destinations: [dest.value],
      channels: current?.channels || [],
    };
    try {
      if (!current) {
        await api("/policies", { method: "POST", body });
        toast("Политика создана");
      } else {
        const res = await api(`/policies/${current.id}/versions`, { method: "POST", body });
        toast(`Версия v${res.version} действует · источников переведено: ${res.sources_moved}` +
          (res.warning ? ` · ${res.warning}` : ""));
      }
      showScreen("policies");
    } catch (e) { err.textContent = e.message; }
  };

  const consequences = current ? el("div", { className: "warn-box" },
    `Версия v${current.version + 1} заменит v${current.version}. Источников перейдёт на неё: ${current.sources_count}. ` +
    (current.alive_points_count
      ? `Новая схема хранения — только для будущих копий; уже снятые точки (${current.alive_points_count}) доживут по прежней.`
      : "Снятых точек у политики пока нет.")) : "";

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("policies") }, "← назад"),
    el("h1", {}, current ? `Новая версия «${current.name}»` : "Новая политика"),
    labeled("Имя", name),
    labeled("Расписание (cron)", cron),
    labeled("Часовой пояс", tz),
    labeled("Метод", methodClass),
    labeled("Хранение (GFS)", preset),
    custom,
    destinations.length
      ? labeled("Назначение", dest)
      : el("div", { className: "warn-box" }, "Назначений нет: заведите папку в разделе «Назначения» ниже на экране политик."),
    consequences,
    el("button", { className: "primary", onclick: save }, current ? `Создать версию v${current.version + 1}` : "Создать"),
    err,
  ));
}

// renderPolicyVersions — история версий: что действует, что и когда менялось.
async function renderPolicyVersions(policyID) {
  const back = el("button", { className: "link", onclick: () => showScreen("policies") }, "← назад");
  render(el("div", {}, back, el("h1", {}, "История версий"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const [policies, destinations] = await Promise.all([api("/policies"), api("/destinations")]);
    const versions = policies.filter((p) => p.id === policyID).sort((a, b) => b.version - a.version);
    const destName = (id) => destinations.find((d) => d.id === id)?.name || id;
    const view = el("div", {}, back, el("h1", {}, "История версий"),
      el("div", { className: "sub", style: "margin-bottom:12px" },
        "Точки, снятые по прежней версии, доживают по её схеме хранения."));
    const list = el("div", { className: "list" });
    view.append(list);
    versions.forEach((p, i) => {
      const prev = versions[i + 1];
      const changed = prev ? policyChanges(prev, p) : [];
      list.append(el("div", { className: "card" },
        el("div", { className: "row" },
          el("span", { className: "dot " + (p.active ? "s-green" : "s-grey") }),
          el("div", { className: "grow" },
            el("div", { className: "title" }, `v${p.version} · ${p.name}${p.active ? " · действует" : ""}`),
            el("div", { className: "sub" }, `создана ${fmtWhen(p.created_at)}`),
            el("div", { className: "sub" }, `${methodTitle(p.method_class)} · ${retentionTitle(p)} · ${p.cron_schedule} (${p.timezone})`),
            el("div", { className: "sub" }, `→ ${(p.destinations || []).map(destName).join(", ") || "нет назначений"}`),
            changed.length ? el("div", { className: "sub", style: "color:var(--warn)" }, `изменено: ${changed.join(", ")}`) : "",
          ),
        ),
      ));
    });
    render(view);
  } catch (e) {
    handleLoadError(e);
  }
}

// policyChanges — что поменялось между версиями, человеческими словами.
function policyChanges(a, b) {
  const out = [];
  if (a.name !== b.name) out.push("имя");
  if (a.cron_schedule !== b.cron_schedule || a.timezone !== b.timezone) out.push("расписание");
  if (a.method_class !== b.method_class) out.push("метод");
  if (retentionTitle(a) !== retentionTitle(b)) out.push("хранение");
  if (JSON.stringify(a.destinations) !== JSON.stringify(b.destinations)) out.push("назначения");
  if (a.encryption_enabled !== b.encryption_enabled) out.push("шифрование");
  return out;
}

// newS3DestinationForm — бакет S3 (AWS и совместимые: Garage, MinIO, Яндекс).
// Описание уходит в журнал намерений, ключи — в секреты под мастер-ключ.
function newS3DestinationForm() {
  const name = el("input", { type: "text", value: "S3" });
  const endpoint = el("input", { type: "text", placeholder: "https://s3.example.ru" });
  const bucket = el("input", { type: "text", placeholder: "backups" });
  const prefix = el("input", { type: "text", value: "archikon" });
  const region = el("input", { type: "text", placeholder: "пусто — спросить у хранилища" });
  const quota = el("input", { type: "number", min: "0", placeholder: "ГБ, если у бакета есть квота" });
  const keyId = el("input", { type: "text", autocomplete: "off" });
  const secret = el("input", { type: "password", autocomplete: "new-password" });
  const throttle = throttleInput();
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    if (!endpoint.value || !bucket.value || !keyId.value || !secret.value) {
      err.textContent = "нужны адрес, бакет и ключ доступа"; return;
    }
    const ep = { endpoint: endpoint.value, bucket: bucket.value };
    if (prefix.value) ep.prefix = prefix.value;
    if (region.value) ep.region = region.value;
    if (Number(quota.value) > 0) ep.quota_bytes = Math.round(Number(quota.value) * 1024 ** 3);
    try {
      await api("/destinations", {
        method: "POST",
        body: {
          name: name.value, plugin_type: "s3", endpoint: ep, throttle_bps: mbpsToBps(throttle.value),
          credentials: { access_key_id: keyId.value, secret_access_key: secret.value },
        },
      });
      toast("Назначение заведено");
      showScreen("policies");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("policies") }, "← назад"),
    el("h1", {}, "Назначение: S3"),
    labeled("Имя", name),
    labeled("Адрес (endpoint)", endpoint),
    labeled("Бакет", bucket),
    labeled("Префикс ключей", prefix),
    labeled("Регион", region),
    labeled("Квота бакета, ГБ", quota),
    labeled("Access key ID", keyId),
    labeled("Secret access key", secret),
    labeled("Ограничение скорости, Мбит/с", throttle),
    el("div", { className: "sub" },
      "Место через S3 не измерить: если у бакета есть квота — укажите, pre-flight будет считать от неё. Versioning без Object Lock — не защита от удаления."),
    el("button", { className: "primary", onclick: save }, "Создать"),
    err,
  ));
}

// ── Ограничение скорости назначения (v1.6) ────────────────────────────────
// Хранится в бит/с (throttle_bps), показывается в Мбит/с (десятичных, как у
// провайдеров). Действует на заливку, самобэкап и проверку; восстановление —
// без ограничения.

function throttleInput(bps = 0) {
  return el("input", { type: "number", min: "0", step: "0.1",
    placeholder: "пусто — без ограничения", value: bps ? String(bps / 1e6) : "" });
}

const mbpsToBps = (v) => (Number(v) > 0 ? Math.round(Number(v) * 1e6) : 0);
const fmtMbps = (bps) => `${+(bps / 1e6).toFixed(2)} Мбит/с`;


const DAY_NAMES = ["Пн", "Вт", "Ср", "Чт", "Пт", "Сб", "Вс"];

// fmtDays — дни окна по-человечески: [1..5] → «Пн–Пт», пусто → «ежедневно».
function fmtDays(days) {
  if (!days || !days.length || days.length === 7) return "ежедневно";
  const sorted = [...days].sort((a, b) => a - b);
  const parts = [];
  for (let i = 0; i < sorted.length; i++) {
    let j = i;
    while (j + 1 < sorted.length && sorted[j + 1] === sorted[j] + 1) j++;
    parts.push(j - i >= 2 ? `${DAY_NAMES[sorted[i] - 1]}–${DAY_NAMES[sorted[j] - 1]}`
      : sorted.slice(i, j + 1).map((d) => DAY_NAMES[d - 1]).join(", "));
    i = j;
  }
  return parts.join(", ");
}

const fmtLimit = (bps) => (bps ? `до ${fmtMbps(bps)}` : "без ограничения");

// speedSummary — скорость назначения в карточке: что действует сейчас,
// обычное ограничение и окна расписания.
function speedSummary(d) {
  const box = el("div", { className: "sub" },
    `скорость сейчас: ${fmtLimit(d.throttle_now_bps)} · обычно: ${fmtLimit(d.throttle_bps)}`);
  const sched = d.throttle_schedule;
  if (sched?.windows?.length) {
    for (const w of sched.windows) {
      box.append(el("div", {}, `${fmtDays(w.days)} ${w.from}–${w.to} — ${fmtLimit(w.bps)}`));
    }
    box.append(el("div", {}, `часовой пояс расписания: ${sched.timezone}`));
  }
  return box;
}

// throttleForm — скорость назначения: обычное ограничение и окна расписания.
// Окно: дни, время с/по («ЧЧ:ММ», конец может быть 24:00, с > по — через
// полночь), лимит в Мбит/с (пусто — в это время без ограничения).
// Срабатывает первое подходящее окно; вне окон — обычное ограничение.
function throttleForm(d) {
  const throttle = throttleInput(d.throttle_bps);
  const tz = el("input", { type: "text",
    value: d.throttle_schedule?.timezone || Intl.DateTimeFormat().resolvedOptions().timeZone || "Asia/Yekaterinburg" });
  const rows = el("div", { className: "stack" });
  const err = el("div", { className: "err" });

  const addRow = (w = { days: [1, 2, 3, 4, 5], from: "08:00", to: "20:00", bps: 10_000_000 }) => {
    const boxes = DAY_NAMES.map((name, i) => {
      const cb = el("input", { type: "checkbox", checked: !w.days?.length || w.days.includes(i + 1) });
      cb.dataset.day = String(i + 1);
      return el("label", { className: "row", style: "gap:2px" }, cb, el("span", {}, name));
    });
    const from = el("input", { type: "text", value: w.from, placeholder: "08:00", style: "width:5em" });
    const to = el("input", { type: "text", value: w.to, placeholder: "20:00", style: "width:5em" });
    const limit = throttleInput(w.bps);
    limit.style.width = "8em";
    const row = el("div", { className: "card" },
      el("div", { className: "row", style: "gap:8px;flex-wrap:wrap" }, ...boxes),
      el("div", { className: "row", style: "gap:8px;margin-top:8px;flex-wrap:wrap" },
        el("span", {}, "с"), from, el("span", {}, "по"), to, el("span", {}, "Мбит/с"), limit,
        el("button", { className: "link", onclick: () => row.remove() }, "удалить")),
    );
    row.collect = () => {
      const days = [...row.querySelectorAll("input[type=checkbox]")]
        .filter((cb) => cb.checked).map((cb) => Number(cb.dataset.day));
      // Не отмечен ни один день — это не «каждый день», а ошибка: окно никогда
      // не сработало бы, и оператор этого не заметил бы.
      if (!days.length) return null;
      return { days: days.length === 7 ? [] : days, from: from.value.trim(), to: to.value.trim(), bps: mbpsToBps(limit.value) };
    };
    rows.append(row);
  };
  for (const w of d.throttle_schedule?.windows || []) addRow(w);

  const save = async () => {
    err.textContent = "";
    const windows = [...rows.children].map((r) => r.collect());
    if (windows.includes(null)) { err.textContent = "в каждом окне отметьте хотя бы один день"; return; }
    const body = { throttle_bps: mbpsToBps(throttle.value) };
    if (windows.length) body.schedule = { timezone: tz.value.trim(), windows };
    try {
      await api(`/destinations/${d.id}/throttle`, { method: "PUT", body });
      toast("Скорость назначения сохранена");
      showScreen("policies");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("policies") }, "← назад"),
    el("h1", {}, "Скорость назначения"),
    el("div", { className: "sub" }, d.name),
    labeled("Обычное ограничение, Мбит/с", throttle),
    el("h2", { style: "margin:12px 0 0" }, "Расписание"),
    el("div", { className: "sub" },
      "Окна проверяются сверху вниз, срабатывает первое подходящее; вне окон — обычное ограничение. Время «с» больше «по» — окно через полночь. Пустой лимит окна — в это время без ограничения."),
    labeled("Часовой пояс расписания", tz),
    rows,
    el("button", { className: "ghost", onclick: () => addRow() }, "+ окно"),
    el("div", { className: "sub" },
      "Действует на заливку копий, самобэкап и проверку; меняется посреди заливки. Восстановление идёт без ограничения — при аварии важна скорость."),
    el("button", { className: "primary", onclick: save }, "Сохранить"),
    err,
  ));
}

// newFolderDestinationForm — назначение «папка». Креды ей не нужны; путь —
// как его видит машина Архикона.
function newFolderDestinationForm() {
  const name = el("input", { type: "text", value: "Локальная папка" });
  const path = el("input", { type: "text", placeholder: "E:\\ArchikonBackups" });
  const throttle = throttleInput();
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    if (!path.value) { err.textContent = "укажите путь"; return; }
    try {
      await api("/destinations", {
        method: "POST",
        body: { name: name.value, plugin_type: "local", endpoint: { path: path.value }, throttle_bps: mbpsToBps(throttle.value) },
      });
      toast("Назначение заведено");
      showScreen("policies");
    } catch (e) { err.textContent = e.message; }
  };

  render(el("div", { className: "stack" },
    el("button", { className: "link", onclick: () => showScreen("policies") }, "← назад"),
    el("h1", {}, "Назначение: папка"),
    labeled("Имя", name),
    labeled("Путь", path),
    labeled("Ограничение скорости, Мбит/с", throttle),
    el("div", { className: "sub" }, "Копия на том же диске, что и база, от отказа диска не спасает — лучше другой диск или шара."),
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
      view.append(grid(...gov.map((a) => alertCard(a, true))));
    }
    if (rest.length) {
      view.append(el("h2", {}, "Операционные и инфо"));
      view.append(grid(...rest.map((a) => alertCard(a, false))));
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

// ── Настройки (§13.2): самобэкап · passphrase · токены доступа ─────────────

async function renderSettings() {
  render(el("div", {}, el("h1", {}, "Настройки"), el("div", { className: "muted" }, "Загрузка…")));
  try {
    const [status, destinations] = await Promise.all([api("/settings/selfbackup"), api("/destinations")]);
    // Токены видит только оператор: наблюдателю API отвечает 403.
    let tokens = null;
    try { tokens = await api("/tokens"); } catch (e) { if (e.status !== 403) throw e; }

    const view = el("div", {}, el("h1", {}, "Настройки"));
    view.append(grid(selfBackupSection(status, destinations), passphraseSection(), tokensSection(tokens)));
    render(view);
    refreshWhile(status.running, "settings");
  } catch (e) {
    handleLoadError(e);
  }
}

// selfBackupSection — без самобэкапа DR невозможен (§12.3): поэтому сначала
// статус — когда был последний и что лежит в назначении, потом настройка.
function selfBackupSection(st, destinations) {
  const destName = (id) => destinations.find((d) => d.id === id)?.name || id;
  const card = el("div", { className: "card" });

  const lines = [];
  if (!st.destination_id) {
    lines.push(el("div", { className: "sub", style: "color:var(--danger)" },
      st.source === "setting" ? "Самобэкап выключен в настройках — DR будет не из чего." : "Самобэкап не настроен — DR будет не из чего."));
  } else {
    lines.push(el("div", { className: "sub" },
      `→ ${destName(st.destination_id)} · раз в ${fmtEvery(st.every)}${st.source === "env" ? " · задано окружением службы" : ""}`));
    lines.push(el("div", { className: "sub" },
      st.running ? "идёт самобэкап…"
        : st.last_at ? `последний ${fmtAgo(st.last_at)}${st.next_at ? ` · следующий ${new Date(st.next_at) <= new Date() ? "скоро" : fmtWhen(st.next_at)}` : ""}`
        : "самобэкапов ещё не было"));
    if (st.last_error) {
      lines.push(el("div", { className: "sub", style: "color:var(--danger)" },
        `не отработал ${fmtAgo(st.last_error_at)}: ${st.last_error}`));
    }
    if (st.stored_error) {
      lines.push(el("div", { className: "sub", style: "color:var(--danger)" }, `назначение не читается: ${st.stored_error}`));
    } else if (st.stored.length) {
      lines.push(el("div", { className: "sub" }, `в назначении: ${st.stored.map((s) =>
        `${fmtWhen(s.created_at)} (${fmtBytes(s.size_bytes)})`).join(", ")}`));
    }
  }

  const dest = el("select", {},
    el("option", { value: "" }, "— выключен —"),
    ...destinations.map((d) => el("option", { value: d.id }, `${d.name} (${d.plugin_type})`)));
  dest.value = st.destination_id || "";
  const every = el("select", {},
    ...[["1h", "каждый час"], ["6h", "каждые 6 часов"], ["12h", "каждые 12 часов"], ["24h", "раз в сутки"]]
      .map(([v, t]) => el("option", { value: v }, t)));
  every.value = ["1h", "6h", "12h", "24h"].includes(st.every) ? st.every : "24h";
  const err = el("div", { className: "err" });

  const save = async () => {
    err.textContent = "";
    if (!dest.value && !confirm("Выключить самобэкап? Без него инстанс не восстановить после потери сервера.")) return;
    try {
      await api("/settings/selfbackup", { method: "PUT", body: { destination_id: dest.value, every: dest.value ? every.value : "" } });
      toast("Настройка самобэкапа сохранена");
      renderSettings();
    } catch (e) { err.textContent = e.message; }
  };
  const runNow = async () => {
    try {
      await api("/settings/selfbackup/run", { method: "POST" });
      toast("Самобэкап запущен");
      setTimeout(renderSettings, 1500);
    } catch (e) { toast(e.message, true); }
  };

  card.append(
    el("div", { className: "title" }, "Самобэкап"),
    ...lines,
    el("div", { className: "stack", style: "margin-top:10px" },
      labeled("Назначение", dest),
      labeled("Период", every),
      el("div", { className: "row", style: "gap:10px" },
        el("button", { className: "ghost", onclick: save }, "Сохранить"),
        st.destination_id ? el("button", { className: "link", onclick: runNow }, "сделать сейчас") : ""),
      err),
  );
  return card;
}

// passphraseSection — смена фразы. Предупреждения — до кнопки: последствия
// смены (переменная службы, прежние самобэкапы) оператор должен знать заранее.
function passphraseSection() {
  const current = el("input", { type: "password", autocomplete: "current-password" });
  const next = el("input", { type: "password", autocomplete: "new-password" });
  const repeat = el("input", { type: "password", autocomplete: "new-password" });
  const err = el("div", { className: "err" });
  const result = el("div");

  const change = async () => {
    err.textContent = "";
    result.replaceChildren();
    if ([...next.value].length < 12) { err.textContent = "новая passphrase — не короче 12 символов"; return; }
    if (next.value !== repeat.value) { err.textContent = "повтор не совпадает"; return; }
    try {
      const res = await api("/instance/passphrase", { method: "PUT", body: { current: current.value, new: next.value } });
      current.value = next.value = repeat.value = "";
      // Итог — в карточке, а не всплывающим окном: напоминание про переменную
      // службы должно остаться перед глазами, пока его не выполнили.
      result.replaceChildren(el("div", { className: "warn-box" },
        el("div", { className: "title" }, "Passphrase сменена"),
        el("div", {}, `Самобэкап: ${res.selfbackup}.`),
        el("div", {}, `Важно: ${res.reminder}.`)));
    } catch (e) { err.textContent = e.message; }
  };

  return el("div", { className: "card" },
    el("div", { className: "title" }, "Passphrase"),
    el("div", { className: "warn-box", style: "margin-top:8px" },
      "Фраза открывает все копии. После смены: поменяйте ARCHIKON_PASSPHRASE у службы (иначе после перезапуска инстанс встанет в LOCKED и попросит фразу здесь); прежние самобэкапы открываются прежней фразой — новый снимется сразу."),
    el("div", { className: "stack", style: "margin-top:10px" },
      labeled("Текущая", current),
      labeled("Новая (от 12 символов)", next),
      labeled("Новая ещё раз", repeat),
      el("button", { className: "ghost", onclick: change }, "Сменить passphrase"),
      err,
      result),
  );
}

// tokensSection — кто может войти. Значение токена показывается один раз —
// в базе только хеш.
function tokensSection(tokens) {
  const card = el("div", { className: "card" }, el("div", { className: "title" }, "Токены доступа"));
  if (tokens === null) {
    card.append(el("div", { className: "sub" }, "Токены видит и выпускает только оператор."));
    return card;
  }

  for (const t of tokens) {
    const role = t.role === "operator" ? "оператор" : "наблюдатель";
    const meta = t.source === "env"
      ? "задан окружением службы"
      : t.revoked_at ? `отозван ${fmtWhen(t.revoked_at)}`
      : `выпущен ${fmtWhen(t.created_at)} · ${t.last_used_at ? `входил ${fmtAgo(t.last_used_at)}` : "ещё не входил"}`;
    const revoke = t.source === "db" && !t.revoked_at
      ? el("button", { className: "link", onclick: () => revokeToken(t) }, "отозвать") : "";
    card.append(el("div", { className: "row", style: "padding:8px 0;border-top:1px solid var(--line)" },
      el("span", { className: "dot " + (t.revoked_at ? "s-grey" : "s-green") }),
      el("div", { className: "grow" },
        el("div", {}, `${t.name}${t.current ? " · это вы" : ""}`),
        el("div", { className: "sub" }, `${role} · ${meta}`)),
      revoke));
  }

  const name = el("input", { type: "text", placeholder: "например, телефон дежурного" });
  const role = el("select", {},
    el("option", { value: "viewer" }, "наблюдатель — только смотреть"),
    el("option", { value: "operator" }, "оператор — смотреть и менять"));
  const issued = el("div");
  const err = el("div", { className: "err" });

  const issue = async () => {
    err.textContent = "";
    if (!name.value.trim()) { err.textContent = "назовите токен — по имени его узнают в списке"; return; }
    try {
      const res = await api("/tokens", { method: "POST", body: { name: name.value, role: role.value } });
      const value = el("input", { type: "text", value: res.token, readOnly: true, onclick: (e) => e.target.select() });
      issued.replaceChildren(el("div", { className: "warn-box", style: "margin-top:8px" },
        el("div", {}, `Токен «${res.name}». Скопируйте сейчас — больше он показан не будет:`),
        value,
        el("button", { className: "link", onclick: async () => {
          try { await navigator.clipboard.writeText(res.token); toast("Скопировано"); }
          catch { value.select(); toast("Выделено — скопируйте вручную"); }
        } }, "скопировать"),
        el("button", { className: "link", style: "margin-left:12px", onclick: renderSettings }, "готово"),
      ));
      name.value = "";
    } catch (e) { err.textContent = e.message; }
  };

  card.append(el("div", { className: "stack", style: "margin-top:12px" },
    labeled("Новый токен", name),
    labeled("Роль", role),
    el("button", { className: "ghost", onclick: issue }, "Выпустить"),
    issued,
    err));
  return card;
}

async function revokeToken(t) {
  const self = t.current ? "\n\nЭто токен, которым вы вошли: после отзыва придётся войти другим." : "";
  if (!confirm(`Отозвать токен «${t.name}»? Им больше нельзя будет войти.${self}`)) return;
  try {
    await api(`/tokens/${t.id}`, { method: "DELETE" });
    toast("Токен отозван");
    if (t.current) { localStorage.removeItem("archikon_token"); location.reload(); return; }
    renderSettings();
  } catch (e) { toast(e.message, true); }
}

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
const kindName = (s) => (s.type === "FILE" ? "файловая"
  : ({ MSSQL: "MS SQL", POSTGRESQL: "PostgreSQL" }[s.engine] || "клиент-серверная"));
const methodTitle = (c) => ({
  SNAPSHOT: "Снимок тома (файловые базы, VSS)",
  PHYSICAL: "BACKUP DATABASE (MS SQL)",
  LOGICAL: "Логическая выгрузка (pg_dump)",
}[c] || c);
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
  SELFBACKUP_FAILED: "Самобэкап не отработал",
}[t] || t);

function fmtBytes(n) {
  if (!n) return "0 Б";
  const u = ["Б", "КБ", "МБ", "ГБ", "ТБ"];
  const i = Math.floor(Math.log(n) / Math.log(1024));
  return `${(n / 1024 ** i).toFixed(i ? 1 : 0)} ${u[i]}`;
}
const shortKey = (k) => k.split("/").pop();

// Время — в поясе браузера оператора: ночью ему важно «во сколько по-моему».
function fmtAgo(iso) {
  const min = Math.round((Date.now() - new Date(iso)) / 60000);
  if (min < 1) return "только что";
  if (min < 60) return `${min} мин назад`;
  const h = Math.round(min / 60);
  if (h < 48) return `${h} ч назад`;
  return `${Math.round(h / 24)} дн назад`;
}

function fmtWhen(iso) {
  const d = new Date(iso);
  const time = d.toLocaleTimeString("ru-RU", { hour: "2-digit", minute: "2-digit" });
  const day = (offset) => {
    const x = new Date();
    x.setDate(x.getDate() + offset);
    return x.toDateString();
  };
  if (d.toDateString() === day(0)) return `сегодня в ${time}`;
  if (d.toDateString() === day(1)) return `завтра в ${time}`;
  if (d.toDateString() === day(-1)) return `вчера в ${time}`;
  return `${d.toLocaleDateString("ru-RU", { day: "2-digit", month: "2-digit" })} в ${time}`;
}

// fmtEvery — период самобэкапа по-человечески: 6h → «6 ч».
const fmtEvery = (s) => (s || "").replace(/^(\d+)h$/, "$1 ч").replace(/^(\d+)m$/, "$1 мин");

function fmtDuration(ms) {
  const s = Math.round(ms / 1000);
  // Время задачи хранится с точностью до секунды.
  if (s < 1) return "меньше секунды";
  if (s < 60) return `${s} с`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m} мин`;
  return `${Math.floor(m / 60)} ч ${m % 60} мин`;
}
const uuid = () => (crypto.randomUUID ? crypto.randomUUID()
  : "xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx".replace(/[xy]/g, (c) => {
      const r = (Math.random() * 16) | 0;
      return (c === "x" ? r : (r & 0x3) | 0x8).toString(16);
    }));

if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js").catch(() => {});
}

boot();
