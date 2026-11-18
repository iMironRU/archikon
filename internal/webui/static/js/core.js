"use strict";
// Архикон — локальный PWA одного инстанса. Здесь общее для всех экранов:
// состояние, построение DOM, иконки, клиент API, словарь статусов, даты и
// размеры, диалог подтверждения.
//
// Принципы (§13.1): показываем проекции, правим намерение; опасное — с явным
// подтверждением в интерфейсе; один вопрос распознавания за раз; статус —
// цветом и словом (бриф §4). API — источник контракта (инв. 25).
//
// Скрипты классические, без сборки: файлы делят глобальную область, порядок
// подключения — в index.html, запускает всё js/shell.js.

const App = {
  token: localStorage.getItem("archikon_token") || "",
  mode: null,
  me: null,      // GET /me: имя машины, роль, имя токена
  route: null,   // { name, arg } из адреса после #
  renders: 0,
  freshAt: 0,    // когда данные последний раз пришли с сервера
  offline: false, // последний запрос до сервера не дошёл
};

const $ = (sel, root = document) => root.querySelector(sel);

// el — элемент со свойствами и детьми. style — строкой, data-* — через dataset.
const el = (tag, props = {}, ...kids) => {
  const { dataset, ...rest } = props || {};
  const node = Object.assign(document.createElement(tag), rest);
  if (dataset) Object.assign(node.dataset, dataset);
  for (const kid of kids.flat()) {
    if (kid === null || kid === undefined || kid === false || kid === "") continue;
    node.append(kid.nodeType ? kid : document.createTextNode(String(kid)));
  }
  return node;
};


// ── Иконки: набор из docs/design/screens/Icons.dc.html, контур 2 px ──────

const ICONS = {
  shield: '<path d="M12 3l8 3v6c0 5-3.5 8-8 9-4.5-1-8-4-8-9V6l8-3z"/><path d="M8.5 12.5l2.5 2.5 4.5-5"/>',
  home: '<path d="M3 11l9-7 9 7v9a1 1 0 0 1-1 1h-5v-6H9v6H4a1 1 0 0 1-1-1v-9z"/>',
  database: '<ellipse cx="12" cy="6" rx="8" ry="3"/><path d="M4 6v12c0 1.7 3.6 3 8 3s8-1.3 8-3V6"/><path d="M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3"/>',
  copies: '<rect x="8" y="8" width="12" height="12" rx="2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2"/>',
  policy: '<path d="M4 6h16M4 12h10M4 18h7"/>',
  bell: '<path d="M6 16V11a6 6 0 0 1 12 0v5l2 2H4l2-2z"/><path d="M10 21h4"/>',
  settings: '<circle cx="12" cy="12" r="3"/><path d="M12 2v3M12 19v3M2 12h3M19 12h3M4.9 4.9l2.1 2.1M17 17l2.1 2.1M4.9 19.1L7 17M17 7l2.1-2.1"/>',
  more: '<circle cx="5" cy="12" r="1.6"/><circle cx="12" cy="12" r="1.6"/><circle cx="19" cy="12" r="1.6"/>',
  error: '<circle cx="12" cy="12" r="9"/><path d="M12 7v6M12 16.5v.5"/>',
  warning: '<path d="M12 4l9 16H3l9-16z"/><path d="M12 10v4M12 17v.5"/>',
  check: '<path d="M5 12.5l4.5 4.5L19 8"/>',
  info: '<circle cx="12" cy="12" r="9"/><path d="M12 11v5M12 7.5v.5"/>',
  question: '<circle cx="12" cy="12" r="9"/><path d="M9.5 9.5a2.5 2.5 0 1 1 3.5 2.3c-.7.3-1 .8-1 1.5"/><path d="M12 17v.5"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  lock: '<rect x="5" y="11" width="14" height="10" rx="2"/><path d="M8 11V7a4 4 0 0 1 8 0v4"/>',
  restore: '<path d="M3 12a9 9 0 1 0 3-6.7"/><path d="M3 4v5h5"/>',
  search: '<circle cx="11" cy="11" r="7"/><path d="M20 20l-3.5-3.5"/>',
  chevronDown: '<path d="M6 9l6 6 6-6"/>',
  chevronRight: '<path d="M9 5l7 7-7 7"/>',
  back: '<path d="M15 5l-7 7 7 7"/>',
  close: '<path d="M6 6l12 12M18 6L6 18"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  eye: '<path d="M2 12s3.5-6 10-6 10 6 10 6-3.5 6-10 6S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>',
  copy: '<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M15 9V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v7a2 2 0 0 0 2 2h3"/>',
  cloud: '<path d="M7 18a4 4 0 0 1-.5-8 6 6 0 0 1 11.5-1.5A4 4 0 0 1 18 18H7z"/>',
  folder: '<path d="M4 7a2 2 0 0 1 2-2h4l2 2h6a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V7z"/>',
  key: '<circle cx="8" cy="12" r="4"/><path d="M12 12h9M18 12v3M21 12v2"/>',
};

// icon — встроенный SVG цвета текста. Разметка — только из ICONS выше.
function icon(name, size = 18, className = "") {
  const t = document.createElement("template");
  t.innerHTML = `<svg class="ic ${className}" width="${size}" height="${size}" viewBox="0 0 24 24" fill="none"` +
    ` stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${ICONS[name] || ""}</svg>`;
  return t.content.firstChild;
}

// ── Клиент API ────────────────────────────────────────────────────────────

class ApiError extends Error {
  constructor(message, status) { super(message); this.status = status; }
}

// api оборачивает fetch: подставляет токен, разбирает ошибки в человеческий
// текст и отмечает свежесть данных для «обновлено N с назад».
async function api(path, { method = "GET", body } = {}) {
  const headers = {};
  if (App.token) headers.Authorization = "Bearer " + App.token;
  if (body) headers["Content-Type"] = "application/json";

  let res;
  try {
    res = await fetch("/api/v1" + path, { method, headers, body: body ? JSON.stringify(body) : undefined });
  } catch {
    App.offline = true;
    updateFreshness();
    throw new ApiError("сервер не отвечает", 0);
  }
  App.offline = false;
  if (method === "GET" && res.ok) App.freshAt = Date.now();
  updateFreshness();

  if (res.status === 423) throw new ApiError("инстанс заблокирован", 423);
  if (res.status === 204) return null;

  let data = null;
  try { data = await res.json(); } catch { /* пустое тело */ }
  if (!res.ok) throw new ApiError(data?.error || `ошибка ${res.status}`, res.status);
  return data;
}

// canOperate — можно ли менять: наблюдателю кнопки действий не показываем
// (API всё равно ответит 403, но кнопка, которая не работает, — враньё).
const canOperate = () => App.me?.role !== "viewer";

// ── Отрисовка ─────────────────────────────────────────────────────────────

// render заменяет содержимое экрана. soft — тихое обновление тех же данных:
// без прыжка прокрутки.
function render(node, { soft = false } = {}) {
  const y = window.scrollY;
  $("#app").replaceChildren(node);
  App.renders++;
  if (soft) window.scrollTo(0, y);
}

// loading — заглушка-скелет, пока данные едут.
function loading(title) {
  const bar = (w, h = 12) => el("div", { className: "skel", style: `width:${w}%;height:${h}px` });
  return el("div", { className: "screen" },
    title ? screenHead(title) : "",
    el("div", { className: "card skel-card" }, bar(40, 14), bar(75), bar(55)),
    el("div", { className: "card skel-card" }, bar(30, 14), bar(65), bar(45)),
  );
}

// screenHead — заголовок экрана: имя, пояснение мелко, действия справа.
function screenHead(title, meta = "", ...actions) {
  return el("header", { className: "screen-head" },
    el("h1", {}, title),
    meta ? el("span", { className: "meta" }, meta) : "",
    actions.length ? el("div", { className: "head-actions" }, ...actions) : "",
  );
}

const overline = (text, ...extra) => el("div", { className: "overline-row" },
  el("h2", { className: "overline" }, text), ...extra);

// pill — статус словом на мягком фоне; dot — точка цвета.
const pill = (text, tone = "neutral") => el("span", { className: `pill ${tone}` }, text);
const dot = (tone = "neutral", big = false) => el("span", { className: `dot ${tone}${big ? " lg" : ""}` });
// status — точка и слово цветом: для таблиц.
const statusText = (text, tone) => el("span", { className: `status ${tone}` }, dot(tone), text);

function button(text, { kind = "secondary", size = "", onclick, disabled = false, title = "" } = {}) {
  return el("button", {
    type: "button", className: `btn ${kind} ${size}`.trim(), onclick, disabled, title,
  }, text);
}

function emptyState(title, text = "", iconName = "") {
  return el("div", { className: "empty-state" },
    iconName ? icon(iconName, 28) : "",
    el("div", { className: "title" }, title),
    text ? el("div", { className: "text" }, text) : "",
  );
}

function toast(text, bad = false) {
  const t = $("#toast");
  t.textContent = text;
  t.className = "show" + (bad ? " bad" : "");
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => (t.className = ""), 3200);
}

function labeled(text, input) {
  const id = "f" + Math.random().toString(36).slice(2, 8);
  input.id = id;
  return el("div", { className: "field" }, el("label", { htmlFor: id }, text), input);
}

// rowLink — вся строка таблицы ведёт по ссылке; кнопки и ссылки внутри
// работают сами по себе, выделение текста мышью не считается кликом.
function rowLink(tr, href) {
  tr.classList.add("row-link");
  tr.addEventListener("click", (e) => {
    if (e.target.closest("button, a, input, select, label")) return;
    if (String(getSelection()).length) return;
    location.hash = href;
  });
  return tr;
}

// ── Диалог подтверждения (README дизайна п. 5: не confirm()/prompt()) ────

// openDialog — модальное окно; на телефоне — шторка снизу. Возвращает close.
function openDialog(content, { tone = "", label = "", onClose } = {}) {
  const box = el("div", { className: `dialog ${tone}`.trim() });
  box.setAttribute("role", "dialog");
  box.setAttribute("aria-modal", "true");
  if (label) box.setAttribute("aria-label", label);
  box.append(content);
  const overlay = el("div", { className: "overlay" }, box);
  const prevFocus = document.activeElement;

  const close = () => {
    overlay.remove();
    document.removeEventListener("keydown", onKey);
    prevFocus?.focus?.();
    onClose?.();
  };
  const onKey = (e) => { if (e.key === "Escape") close(); };
  overlay.addEventListener("click", (e) => { if (e.target === overlay) close(); });
  document.addEventListener("keydown", onKey);
  document.body.append(overlay);
  (box.querySelector("[autofocus]") || box.querySelector("button"))?.focus();
  return close;
}

// confirmDialog — «да/нет» с ценой действия в тексте. typed — опасное:
// кнопка оживает, только когда введено это слово (образец — Tokens.dc.html).
function confirmDialog({ title, text, ok = "Подтвердить", cancel = "Оставить", danger = false, typed = "" }) {
  return new Promise((resolve) => {
    let answered = false;
    const finish = (yes) => { answered = true; resolve(yes); close(); };
    const okBtn = button(ok, { kind: danger ? "danger-outline" : "primary", onclick: () => finish(true) });
    const body = el("div", { className: "dialog-body" },
      el("div", { className: "dialog-title" }, title),
      text ? el("div", { className: "dialog-text" }, text) : "",
    );
    if (typed) {
      okBtn.disabled = true;
      const input = el("input", { type: "text", placeholder: typed, autocomplete: "off", autofocus: true });
      input.addEventListener("input", () => { okBtn.disabled = input.value.trim() !== typed; });
      body.append(labeled(`Введите «${typed}», чтобы подтвердить`, input));
    }
    body.append(el("div", { className: "dialog-actions" },
      button(cancel, { onclick: () => finish(false) }), okBtn));
    const close = openDialog(body, { tone: danger && typed ? "danger" : "", label: title,
      onClose: () => { if (!answered) resolve(false); } });
  });
}

// ── Словарь (бриф §4) ─────────────────────────────────────────────────────

const roleName = (r) => ({ ORIGINAL: "оригинал", COPY: "копия", FORK: "форк" }[r] || r);
const roleTitle = (r) => ({ ORIGINAL: "Оригинал", COPY: "Копия", FORK: "Форк" }[r] || r);
const kindName = (s) => (s.type === "FILE" ? "файловая"
  : ({ MSSQL: "MS SQL", POSTGRESQL: "PostgreSQL" }[s.engine] || "клиент-серверная"));
const kindTitle = (s) => (s.type === "FILE" ? "Файловая" : kindName(s));
const methodTitle = (c) => ({
  SNAPSHOT: "Снимок тома (файловые базы, VSS)",
  PHYSICAL: "BACKUP DATABASE (MS SQL)",
  LOGICAL: "Логическая выгрузка (pg_dump)",
}[c] || c);
const methodWords = (c) => ({
  SNAPSHOT: "снимок тома",
  PHYSICAL: "резервная копия средствами MS SQL",
  LOGICAL: "выгрузка PostgreSQL (pg_dump)",
}[c] || c);
const methodShort = (c) => ({ SNAPSHOT: "Снимок", PHYSICAL: "MS SQL", LOGICAL: "pg_dump" }[c] || c);
const alertTitle = (t) => ({
  BACKUP_FAILED: "Задача бэкапа упала",
  NO_BACKUP_FOR_DAYS: "База давно не копировалась",
  PREFLIGHT_REFUSED: "Копию не начали: проверка перед копией не прошла",
  VERIFY_REGRESSION: "Копия перестала быть восстановимой",
  INTEGRITY_FAILED: "Файл копии побился или пропал",
  COPY_DETECTED: "Найдена копия защищаемых данных",
  OVERWRITE_DETECTED: "На месте базы оказалась чужая",
  FORK_CREATED: "Появилась копия данных",
  DESTRUCTIVE_RESTORE_DONE: "База затёрта восстановлением",
  COORDINATE_DRIFT: "База переехала",
  SELFBACKUP_FAILED: "Самобэкап не отработал",
  LOW_SPACE: "Мало места в хранилище",
  SOURCE_NOT_READY: "Копию снять не получится",
  STORAGE_UNREACHABLE: "Хранилище недоступно",
  SELFBACKUP_NOT_CONFIGURED: "Самобэкап не настроен",
  SCAN_SOURCE_FAILED: "Сканер не видит источник баз",
  ROTATION_DONE: "Ротация отработала",
  ROTATION_DELETE_FAILED: "Ротация не смогла удалить копии",
}[t] || t);
const severityWord = (s) => ({ HIGH: "важно", MEDIUM: "внимание", LOW: "к сведению" }[s] || s);

// needsCredentials — клиент-серверной базе без учётки копию не снять (мастер §14).
const needsCredentials = (s) => s.type === "CLIENT_SERVER" && !s.has_credentials;

// RPO по умолчанию у ядра — 48 ч (DefaultRPO): дольше без копии — тревога.
const STALE_HOURS = 48;

// baseState — что с базой одним словом и цветом (бриф §4) и почему.
// rank — порядок в списках: проблемные первыми.
function baseState(s) {
  const last = s.last_task;
  const running = last?.status === "RUNNING";
  const st = (word, tone, rank, reason = "") => ({ word, tone, rank, reason, running });
  switch (s.status) {
    case "LOST":
      return st("Пропала", "danger", 0, "Сервер больше не видит базу: её удалили или перенесли. Копии не снимаются.");
    case "DISPLACED":
      return st("Подменена", "danger", 0, "На месте базы теперь другая база. Копии не снимаются.");
    case "DEGRADED":
      return st("Копию снять нельзя", "warn", 1, needsCredentials(s)
        ? `Не задана учётка бэкапа для ${kindName(s)}.`
        : notReadyReason(s) || (last?.status === "FAILED" && last.error) || "База видна, но копию снять не удаётся.");
    case "PARKED":
      return st("Ждёт решения", "warn", 2, "Похожа на копию другой базы — нужен ответ оператора.");
    case "DISCOVERED":
      return st("Найдена", "neutral", 5, "Найдена, ещё проверяется.");
    case "IGNORED":
      return st("Копия, не трогать", "neutral", 6);
    case "ABSORBED":
      return st("Поглощена", "neutral", 6);
  }
  if (!s.policy_id) return st("Без защиты", "neutral", 4);
  if (running) return st("Идёт копия", "neutral", 3);
  if (needsCredentials(s)) return st("Нет учётки", "warn", 1, `Не задана учётка бэкапа для ${kindName(s)} — копию снять нельзя.`);
  // Самопроверка (v1.18): ночная копия не получится — видно заранее, а не
  // по упавшей задаче.
  if (notReadyReason(s)) return st("Копию снять нельзя", "warn", 1, notReadyReason(s));
  if (last?.status === "FAILED") return st("Копия упала", "warn", 1, last.error || "Последняя задача упала без причины.");
  const hours = s.last_success_at ? (Date.now() - new Date(s.last_success_at)) / 3600e3 : 0;
  if (hours > STALE_HOURS) {
    const days = Math.floor(hours / 24);
    return st(`${days} ${plural(days, ["день", "дня", "дней"])} без копии`, "warn", 1,
      "Копий давно нет, хотя по расписанию должны быть.");
  }
  return st("Защищена", "ok", 3);
}

// notReadyReason — причина, по которой самопроверка считает, что копию снять
// не получится; пусто — готова или ещё не проверялась.
function notReadyReason(s) {
  const r = s.readiness;
  if (!r || r.ok) return "";
  return (r.reasons || []).join("; ") || "Проверка перед копией не прошла.";
}

// readinessLine — итог последней проверки словами: «копию снять можно ·
// проверено 12 мин назад».
function readinessLine(s) {
  const r = s.readiness;
  if (!r) return null;
  const when = r.checked_at ? ` · проверено ${fmtAgo(r.checked_at)}` : "";
  return r.ok
    ? { tone: "ok", text: `копию снять можно${r.method ? " · " + r.method : ""}${when}` }
    : { tone: "warn", text: `${notReadyReason(s)}${when}` };
}

// pointState — можно ли восстанавливаться из копии и почему (бриф §4).
function pointState(p) {
  if (p.artifact_state !== "ALIVE") return { tone: "neutral", word: "срок вышел", long: "срок хранения вышел — копии больше нет" };
  if (p.restorable) {
    const when = p.last_deep_verify_at ? fmtShort(p.last_deep_verify_at) : "";
    return { tone: "ok", word: when ? `проверена · ${when}` : "проверена", long: `проверена${when ? " " + when : ""} — можно восстанавливать` };
  }
  if (p.trust_status === "CONFIRMED") return { tone: "warn", word: "недоступна", long: "проверена, но сейчас недоступна" };
  // Проверка была, а доверия нет — копия её не прошла (verify отмечает время
  // любой законченной проверки, удачной или нет).
  if (p.last_deep_verify_at) {
    return { tone: "warn", word: `не прошла проверку · ${fmtDay(p.last_deep_verify_at)}`, long: "не прошла проверку — восстанавливать нельзя", failed: true };
  }
  return { tone: "warn", word: "ещё не проверена", long: "ещё не проверена — восстанавливать нельзя" };
}

// keepKind — тип точки по флагам хранения: месячная важнее недельной.
const keepKind = (p) => (p.keep?.monthly ? "месячная" : p.keep?.weekly ? "недельная" : p.keep?.daily ? "дневная" : "");
// Виды хранилищ (v1.20) — название для людей и значок.
const STORAGE_KINDS = { local: "Папка", s3: "S3", sftp: "SFTP", ftp: "FTP", yandex_disk: "Яндекс Диск" };
const storageKind = (t) => STORAGE_KINDS[t] || t;
const storageIcon = (t) => (t === "local" ? "folder" : "cloud");
// storageWhere — где лежит хранилище, по его описанию: путь, сервер, бакет.
function storageWhere(x) {
  const ep = x.endpoint || {};
  const hostPort = (def) => (ep.host ? `${ep.host}${ep.port && ep.port !== def ? ":" + ep.port : ""}` : "");
  switch (x.plugin_type) {
    case "local": return `Папка · ${ep.path || ""}`;
    case "s3": return ["S3", ep.endpoint && ep.endpoint.replace(/^https?:\/\//, ""), ep.bucket && `бакет ${ep.bucket}${ep.prefix ? "/" + ep.prefix : ""}`, ep.region].filter(Boolean).join(" · ");
    case "sftp": return ["SFTP", hostPort(22), ep.path].filter(Boolean).join(" · ");
    // Слабое место FTP видно на карточке, а не только в форме (v1.21).
    case "ftp": return [ep.tls ? "FTPS" : "FTP", hostPort(ep.tls === "implicit" ? 990 : 21), ep.path,
      !ep.tls ? "без шифрования" : ep.tls_insecure && "сертификат не проверяется"].filter(Boolean).join(" · ");
    case "yandex_disk": return ["Яндекс Диск", ep.path || "disk:/Archikon"].join(" · ");
  }
  return storageKind(x.plugin_type);
}
// whereStored — хранилище точки коротко: «S3 backups-1c», «SFTP Архив».
const whereStored = (p) => [storageKind(p.plugin_type), p.destination_name].filter(Boolean).join(" ");

// ── Расписание и хранение словами ─────────────────────────────────────────

const WEEKLY = ["по воскресеньям", "по понедельникам", "по вторникам", "по средам",
  "по четвергам", "по пятницам", "по субботам", "по воскресеньям"];
const TZ_WORDS = {
  "Europe/Moscow": "по Москве", "Europe/Kaliningrad": "по Калининграду", "Europe/Samara": "по Самаре",
  "Asia/Yekaterinburg": "по Екатеринбургу", "Asia/Omsk": "по Омску", "Asia/Novosibirsk": "по Новосибирску",
  "Asia/Krasnoyarsk": "по Красноярску", "Asia/Irkutsk": "по Иркутску", "Asia/Vladivostok": "по Владивостоку",
  UTC: "по UTC",
};

// humanCron — расписание политики словами (README дизайна: «каждый день в
// 03:00 по Москве»). Чего не разобрали — показываем cron как есть.
function humanCron(cron, tz) {
  const f = (cron || "").trim().split(/\s+/);
  let when = null;
  if (f.length === 5 && f[2] === "*" && f[3] === "*") {
    const [mi, h, , , dow] = f;
    const at = /^\d+$/.test(mi) && /^\d+$/.test(h) ? `в ${h.padStart(2, "0")}:${mi.padStart(2, "0")}` : null;
    const every = /^\*\/(\d+)$/.exec(h);
    if (at && dow === "*") when = `каждый день ${at}`;
    else if (at && dow === "1-5") when = `по будням ${at}`;
    else if (at && ["0,6", "6,0", "6-7"].includes(dow)) when = `по выходным ${at}`;
    else if (at && /^[0-7]$/.test(dow)) when = `${WEEKLY[Number(dow)]} ${at}`;
    else if (every && /^\d+$/.test(mi) && dow === "*") {
      when = `каждые ${every[1]} ч` + (mi !== "0" ? `, в :${mi.padStart(2, "0")}` : "");
    }
  }
  if (!when) return `по cron «${cron}»${tz ? ` (${tz})` : ""}`;
  return `${when} ${TZ_WORDS[tz] || (tz ? `(${tz})` : "")}`.trim();
}

// Схемы пресетов фиксированы: для них сервер берёт пресет, а не числа (§10.3).
const GFS_PRESETS = {
  SIMPLE: { daily: 7, weekly: 0, monthly: 0 },
  GFS_CLASSIC: { daily: 7, weekly: 4, monthly: 12 },
  LONG: { daily: 14, weekly: 8, monthly: 24 },
};
const PRESET_NAMES = { SIMPLE: "Простая", GFS_CLASSIC: "Классика GFS", LONG: "Долгая", CUSTOM: "Своя" };

const gfsOf = (p) => GFS_PRESETS[p.retention_preset] || p.retention_gfs || {};
function retentionTitle(p) {
  const g = gfsOf(p);
  return `${PRESET_NAMES[p.retention_preset] || p.retention_preset} ${g.daily ?? 0}-${g.weekly ?? 0}-${g.monthly ?? 0}`;
}
// retentionWords — «7 дневных · 4 недельных · 12 месячных».
function retentionWords(p) {
  const g = gfsOf(p);
  const one = (n, single, many) => `${n} ${n % 10 === 1 && n % 100 !== 11 ? single : many}`;
  const parts = [];
  if (g.daily) parts.push(one(g.daily, "дневная", "дневных"));
  if (g.weekly) parts.push(one(g.weekly, "недельная", "недельных"));
  if (g.monthly) parts.push(one(g.monthly, "месячная", "месячных"));
  return parts.join(" · ") || "не хранить";
}

// ── Где лежит база ────────────────────────────────────────────────────────

// placeOf — адрес базы для людей: сервер и имя базы или каталог. Координата
// нормализована сервером (инв. 11); порт по умолчанию не показываем.
function placeOf(s) {
  if (s.type === "FILE") return { server: "", db: "", path: s.coordinate, short: s.coordinate };
  const m = /^(.*):(\d+)\/(.*)$/.exec(s.coordinate || "");
  if (!m) return { server: s.coordinate, db: "", path: "", short: s.coordinate };
  const defaultPort = { MSSQL: "1433", POSTGRESQL: "5432" }[s.engine];
  const server = m[2] === defaultPort ? m[1] : `${m[1]}:${m[2]}`;
  return { server, db: m[3], path: "", short: server };
}

// brokenText — в строке «�» вместо букв: так сохранялись имена, отправленные
// не в UTF-8 до v1.16. Исходные буквы потеряны — показываем, что имя надо задать.
const brokenText = (s) => typeof s === "string" && s.includes("\uFFFD");

// ── Числа, размеры, время ─────────────────────────────────────────────────

function plural(n, [one, few, many]) {
  const a = Math.abs(n) % 100, b = a % 10;
  if (a > 10 && a < 20) return many;
  if (b === 1) return one;
  if (b >= 2 && b <= 4) return few;
  return many;
}

function fmtBytes(n) {
  if (!n) return "0 Б";
  const u = ["Б", "КБ", "МБ", "ГБ", "ТБ"];
  const i = Math.min(u.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  const v = n / 1024 ** i;
  return `${v.toLocaleString("ru-RU", { maximumFractionDigits: i && v < 100 ? 1 : 0 })} ${u[i]}`;
}
// fmtSpeed — «1,3 МБ/с»: скорость фазы; видно, насколько забит канал (v1.x).
function fmtSpeed(bps) {
  if (!bps) return "";
  const u = ["Б/с", "КБ/с", "МБ/с", "ГБ/с"];
  const i = Math.min(u.length - 1, Math.floor(Math.log(bps) / Math.log(1024)));
  const v = bps / 1024 ** i;
  return `${v.toLocaleString("ru-RU", { maximumFractionDigits: i && v < 100 ? 1 : 0 })} ${u[i]}`;
}
const shortKey = (k) => (k || "").split("/").pop();

// Время — в поясе браузера оператора: ночью ему важно «во сколько по-моему».
function fmtAgo(iso) {
  const min = Math.round((Date.now() - new Date(iso)) / 60000);
  if (min < 1) return "только что";
  if (min < 60) return `${min} мин назад`;
  const h = Math.round(min / 60);
  if (h < 48) return `${h} ч назад`;
  const d = Math.round(h / 24);
  return `${d} ${plural(d, ["день", "дня", "дней"])} назад`;
}

const dayDiff = (d) => {
  const a = new Date(d); a.setHours(0, 0, 0, 0);
  const b = new Date(); b.setHours(0, 0, 0, 0);
  return Math.round((a - b) / 86400e3);
};
const hhmm = (d) => d.toLocaleTimeString("ru-RU", { hour: "2-digit", minute: "2-digit" });

// fmtShort — «сегодня, 03:02», «вчера, 03:01», «5 окт, 03:00» (как в макетах).
function fmtShort(iso) {
  const d = new Date(iso);
  const diff = dayDiff(d);
  const day = { 0: "сегодня", [-1]: "вчера", 1: "завтра" }[diff];
  if (day) return `${day}, ${hhmm(d)}`;
  const opts = { day: "numeric", month: "short" };
  if (d.getFullYear() !== new Date().getFullYear()) opts.year = "numeric";
  return `${d.toLocaleDateString("ru-RU", opts).replace(".", "")}, ${hhmm(d)}`;
}

// fmtDay — «5 окт» (год — только если не текущий).
function fmtDay(iso) {
  const d = new Date(iso);
  const opts = { day: "numeric", month: "short" };
  if (d.getFullYear() !== new Date().getFullYear()) opts.year = "numeric";
  return d.toLocaleDateString("ru-RU", opts).replace(".", "").replace(/\s*г\.?$/, "");
}

// fmtWhen — «сегодня в 03:02»: для фраз «последний … / следующий …».
function fmtWhen(iso) {
  const d = new Date(iso);
  const day = { 0: "сегодня", [-1]: "вчера", 1: "завтра" }[dayDiff(d)];
  if (day) return `${day} в ${hhmm(d)}`;
  return `${d.toLocaleDateString("ru-RU", { day: "2-digit", month: "2-digit" })} в ${hhmm(d)}`;
}

// fmtDate — «7 октября 2027»: сроки хранения.
const fmtDate = (iso) => new Date(iso).toLocaleDateString("ru-RU", { day: "numeric", month: "long", year: "numeric" }).replace(/\s*г\.$/, "");

// fmtEvery — период самобэкапа по-человечески: 6h → «6 ч».
const fmtEvery = (s) => (s || "").replace(/^(\d+)h$/, "$1 ч").replace(/^(\d+)m$/, "$1 мин");

// fmtDuration — «6 мин 12 с»: длительность задачи (точность — секунда).
function fmtDuration(ms) {
  const s = Math.round(ms / 1000);
  if (s < 1) return "меньше секунды";
  if (s < 60) return `${s} с`;
  if (s < 3600) return `${Math.floor(s / 60)} мин${s % 60 ? ` ${String(s % 60).padStart(2, "0")} с` : ""}`;
  const m = Math.round(s / 60);
  return `${Math.floor(m / 60)} ч${m % 60 ? ` ${m % 60} мин` : ""}`;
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
  if (pr.speed_bps) parts.push(fmtSpeed(pr.speed_bps));
  if (pr.eta_seconds >= 1) parts.push(`~${fmtDuration(pr.eta_seconds * 1000)}`);
  return parts.join(" · ");
}

// progressBar — полоска хода; tone — цвет заливки.
function progressBar(percent, tone = "warn") {
  return el("div", { className: "bar" },
    el("div", { className: `fill ${tone}`, style: `width:${Math.max(0, Math.min(100, percent || 0))}%` }));
}

const uuid = () => (crypto.randomUUID ? crypto.randomUUID()
  : "xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx".replace(/[xy]/g, (c) => {
      const r = (Math.random() * 16) | 0;
      return (c === "x" ? r : (r & 0x3) | 0x8).toString(16);
    }));
