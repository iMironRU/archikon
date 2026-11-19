"use strict";
// Алерты (макет M-Alerts): персональные данные отдельно и сверху — они не
// скрываются и после подтверждения (инв. 26); операционные — пока не
// подтверждены; «для сведения» — серым. Подтверждение — «увидел, занимаюсь»
// (v1.13), отдельный факт рядом с алертом.

const AlertFilters = { view: "open" };

const ALERT_VIEWS = {
  open: ["Открытые", (a) => a.class === "GOVERNANCE" || !a.acked_at],
  high: ["Важные", (a) => a.severity === "HIGH"],
  acked: ["Подтверждённые", (a) => !!a.acked_at],
  all: ["Все", () => true],
};

async function renderAlerts({ soft = false } = {}) {
  if (!soft) render(loading("Алерты"));
  let alerts, sources;
  try {
    let destinations;
    [alerts, sources, destinations] = await Promise.all([api("/alerts"), api("/sources"), api("/destinations")]);
    // Имя хранилища в алерте — то, что было на момент алерта; если оно с тех
    // пор исправлено (было испорчено кодировкой), показываем нынешнее.
    for (const a of alerts) {
      const d = destinations.find((x) => x.id === a.payload?.destination_id);
      if (d && brokenText(a.payload["хранилище"])) a.payload["хранилище"] = d.name;
    }
  } catch (e) {
    return handleLoadError(e);
  }
  badgesFrom(sources, alerts.filter((a) => !a.acked_at));

  const open = alerts.filter((a) => !a.acked_at).length;
  const view = el("div", { className: "screen alerts" },
    screenHead("Алерты", open ? `${open} ${plural(open, ["открытый", "открытых", "открытых"])}` : "все подтверждены"));

  const results = el("div", { className: "alert-sections" });
  const chips = el("div", { className: "chips" });
  const draw = () => {
    chips.replaceChildren(...Object.entries(ALERT_VIEWS).map(([key, [label, fn]]) =>
      el("button", {
        type: "button", className: `chip${AlertFilters.view === key ? " on" : ""}`,
        onclick: () => { AlertFilters.view = key; draw(); },
      }, `${label} · ${alerts.filter(fn).length}`)));
    results.replaceChildren(...alertSections(alerts.filter(ALERT_VIEWS[AlertFilters.view][1]), sources));
  };
  // «Подтвердить все открытые» — для случая, когда причина уже найдена и
  // десятки карточек читать незачем.
  const bulk = el("div", { className: "toolbar-end" });
  const drawBulk = () => {
    const unacked = alerts.filter((a) => !a.acked_at);
    bulk.replaceChildren(...(canOperate() && unacked.length
      ? [button(`Подтвердить все открытые · ${unacked.length}`, {
        size: "md",
        onclick: () => ackAlerts(unacked, `Подтвердить все открытые алерты (${unacked.length})?`),
      })]
      : []));
  };
  drawBulk();
  draw();
  view.append(el("div", { className: "toolbar" }, chips, bulk), results);
  render(view, { soft });
  scheduleRefresh(false);
}

function alertSections(alerts, sources) {
  if (!alerts.length) {
    return [emptyState(AlertFilters.view === "open" ? "Открытых алертов нет" : "Алертов нет",
      AlertFilters.view === "open" ? "Всё, что требовало внимания, подтверждено." : "", "bell")];
  }
  const gov = alerts.filter((a) => a.class === "GOVERNANCE");
  const ops = alerts.filter((a) => a.class === "OPERATIONAL");
  const info = alerts.filter((a) => a.class !== "GOVERNANCE" && a.class !== "OPERATIONAL");
  const out = [];
  if (gov.length) {
    out.push(el("section", { className: "section gov-section" },
      overline("Персональные данные · governance", el("span", { className: "overline-note" }, "не скрываются")),
      ...gov.map((a) => alertCard(a, sources))));
  }
  if (ops.length) {
    // Одна причина — один случай: когда недоступна СУБД, алертов столько же,
    // сколько баз, и подтверждать их по одному значит не читать их вовсе.
    const groups = groupByCause(ops);
    const big = groups.filter((g) => g.list.length >= ALERT_GROUP_MIN)
      .sort((a, b) => b.list.length - a.list.length);
    const single = ops.filter((a) => !big.some((g) => g.list.includes(a)));
    out.push(el("section", { className: "section" }, overline("Операционные"),
      ...big.map((g) => alertGroupCard(g, sources)),
      ...single.map((a) => alertCard(a, sources))));
  }
  if (info.length) {
    out.push(el("section", { className: "section" }, overline("Для сведения"), ...info.map((a) => alertCard(a, sources))));
  }
  return out;
}

// ALERT_GROUP_MIN — с какого числа одинаковых алертов показывать сводную карточку.
const ALERT_GROUP_MIN = 3;

// causeKey — то, что делает алерты «одним случаем»: тип, важность и текст
// причины. Для групповых алертов планировщика причина уже одна на всех.
function causeKey(a) {
  // У самопроверки источника причина лежит в reasons[] — без этого все
  // SOURCE_NOT_READY выглядели одной причиной, хотя у части виноват хост,
  // а у части недоступный каталог staging.
  const reasons = pl(a, "reasons");
  const raw = pl(a, "reason") || pl(a, "причина") || pl(a, "group")
    || (Array.isArray(reasons) ? reasons.join("; ") : "");
  return String(raw).trim().slice(0, 200);
}

function groupByCause(alerts) {
  const map = new Map();
  for (const a of alerts) {
    const key = [a.type, a.severity, causeKey(a)].join("|");
    if (!map.has(key)) map.set(key, { key, list: [] });
    map.get(key).list.push(a);
  }
  return [...map.values()];
}

// causeWords — причина словами человека: короткий заголовок и объяснение.
// Драйвер пишет «lookup HOST: no such host» или «login error»; оператору нужно
// «СУБД не находится по имени» и «неверная учётка», а техническая строка —
// под раскрытием.
const CAUSE_WORDS = [
  { test: (t) => t.includes("vss") && t.includes("privileges"),
    title: "Нет прав на снимок тома",
    text: "Для снимка тома нужны права администратора: службе их не дали (VSS)." },
  { test: (t) => t.includes("не реализован") || t.includes("not implemented"),
    title: "Способ копии не реализован",
    text: "Для этой платформы у Архикона нет способа снять копию такого источника." },
  { test: (t) => t.includes("no such file") || t.includes("not found") || t.includes("не найден"),
    title: "Каталог не найден",
    text: "Каталог или сетевой ресурс не найден: путь изменился или доступ к шаре закрыт." },
  { test: (t) => t.includes("no such host") || t.includes("lookup"),
    title: "Сервер не находится по имени",
    text: "Сервер не отвечает по имени: выключен, переименован или указан не тот адрес." },
  { test: (t) => t.includes("login error") || t.includes("login failed") || t.includes("недействительн"),
    title: "СУБД не пускает учётку бэкапа",
    text: "СУБД отклоняет вход: пароль учётки устарел или с неё сняли права." },
  { test: (t) => t.includes("unable to open tcp") || t.includes("connection refused") || t.includes("no connection could be made"),
    title: "СУБД не принимает соединения",
    text: "Порт СУБД закрыт: служба не запущена или соединение блокирует фаервол." },
  { test: (t) => t.includes("access is denied") || t.includes("permission denied") || t.includes("отказано в доступе"),
    title: "Нет прав на файл или каталог",
    text: "Учётке службы не хватает прав на файл или каталог базы." },
  { test: (t) => t.includes("timeout") || t.includes("таймаут") || t.includes("deadline"),
    title: "Сервер не ответил вовремя",
    text: "Сервер не ответил за отведённое время: перегружен или сеть недоступна." },
  { test: (t) => t.includes("нет места") || t.includes("no space"),
    title: "Кончилось место",
    text: "На назначении не хватает места: копии не снимаются." },
  { test: (t) => t.includes("другой процесс") || t.includes("locked") || t.includes("занят"),
    title: "База занята другим процессом",
    text: "Базу держит другой процесс: сеанс 1С или запущенный сервер." },
];

function causeWords(raw) {
  const t = String(raw).toLowerCase();
  for (const c of CAUSE_WORDS) {
    if (c.test(t)) return { title: c.title, text: c.text };
  }
  return { title: "", text: "" };
}

// alertGroupCard — один случай вместо десятка карточек: причина словами,
// список баз (5 + «и ещё N»), подтверждение всей группы и техническая строка
// под раскрытием.
function alertGroupCard(group, sources) {
  const list = group.list;
  const raw = causeKey(list[0]) || pl(list[0], "group") || "";
  const words = causeWords(raw);
  const names = [...new Set(list.map((a) => a.source_name).filter(Boolean))];
  const shown = names.slice(0, 5);
  const more = names.length - shown.length;
  const first = list[0];
  const s = sources.find((x) => x.native_id === first.source_ref);
  const tone = first.severity === "HIGH" ? "danger" : "warn";

  const actions = [];
  const unacked = list.filter((a) => !a.acked_at);
  if (canOperate() && unacked.length) {
    actions.push(button(`Подтвердить все · ${unacked.length}`, {
      kind: tone === "danger" ? "danger-outline" : "outline", size: "md",
      onclick: () => ackAlerts(list, `Подтвердить ${unacked.length} алертов одной причины?`),
    }));
  }
  if (names.length) actions.push(button("Показать базы", { size: "md", onclick: () => go("bases") }));

  const detail = raw
    ? el("details", { className: "alert-more" },
      el("summary", {}, "Технические подробности"),
      el("div", { className: "alert-raw mono" }, raw))
    : "";

  return el("article", { className: `alert-card ${tone}` },
    el("div", { className: "alert-head" },
      dot(tone, true),
      el("div", { className: "alert-title" },
        `${words.title || alertTitle(first.type)} — ${names.length || list.length} ${plural(names.length || list.length, ["база", "базы", "баз"])}`),
      first.severity === "HIGH" ? el("span", { className: "alert-tag danger-text" }, "ВАЖНО") : ""),
    el("div", { className: "alert-text" },
      words.text || "Причина одна на все — подробности в технической строке.",
      shown.length ? ` Базы: ${shown.join(", ")}${more > 0 ? ` и ещё ${more}` : ""}.` : ""),
    el("div", { className: "alert-meta" },
      el("span", {}, `последний — ${fmtShort(list[0].created_at)}`),
      unacked.length ? "" : el("span", { className: "alert-acked" }, icon("check", 14), "вся группа подтверждена")),
    detail,
    actions.length ? el("div", { className: "alert-actions" }, ...actions) : "",
  );
}

// alertCard — алерт карточкой: что случилось словами, когда и с какой базой,
// подтверждение и куда идти чинить.
function alertCard(a, sources) {
  const gov = a.class === "GOVERNANCE";
  const infoClass = !gov && a.class !== "OPERATIONAL";
  const tone = gov ? "gov" : infoClass ? "neutral" : { HIGH: "danger", MEDIUM: "warn" }[a.severity] || "neutral";
  const s = sources.find((x) => x.native_id === a.source_ref);
  const text = alertText(a, s);

  const actions = [];
  if (canOperate() && !a.acked_at && !infoClass) {
    actions.push(button(gov ? "Подтвердить" : "Увидел, занимаюсь", {
      kind: gov ? "gov-outline" : tone === "danger" ? "danger-outline" : "outline", size: "md",
      onclick: () => ackAlert(a),
    }));
  }
  const link = alertLink(a, s);
  if (link) actions.push(link);

  return el("article", { className: `alert-card ${tone}${a.acked_at ? " acked" : ""}` },
    el("div", { className: "alert-head" },
      gov ? "" : dot(tone, true),
      el("div", { className: "alert-title" }, alertHeadline(a, s)),
      !gov && a.severity === "HIGH" && !infoClass ? el("span", { className: "alert-tag danger-text" }, "ВАЖНО") : "",
      infoClass ? el("span", { className: "alert-tag muted" }, "ИНФО") : ""),
    text ? el("div", { className: "alert-text" }, text) : "",
    el("div", { className: "alert-meta" },
      el("span", {}, [fmtShort(a.created_at), a.source_name || s?.name].filter(Boolean).join(" · ")),
      a.acked_at ? el("span", { className: "alert-acked" }, icon("check", 14), `подтвердил ${a.acked_by}`) : ""),
    actions.length ? el("div", { className: "alert-actions" }, ...actions) : "",
  );
}

const pl = (a, key) => a.payload?.[key];

// alertHeadline — заголовок с именем базы, где оно есть.
function alertHeadline(a, s) {
  const name = a.source_name || s?.name;
  switch (a.type) {
    case "BACKUP_FAILED": return name ? `Задача упала: ${name}` : alertTitle(a.type);
    case "NO_BACKUP_FOR_DAYS": {
      const h = pl(a, "часов_без_копии");
      const words = h >= 48 ? `${Math.floor(h / 24)} ${plural(Math.floor(h / 24), ["день", "дня", "дней"])}` : h ? `${h} ч` : "давно";
      return name ? `${name} не копировалась ${words}` : alertTitle(a.type);
    }
    case "COPY_DETECTED": return name ? `Найдена копия защищаемой базы: ${name}` : alertTitle(a.type);
    case "DESTRUCTIVE_RESTORE_DONE": return name ? `База ${name} затёрта восстановлением` : alertTitle(a.type);
    case "LOW_SPACE": return pl(a, "хранилище") ? `Мало места: ${pl(a, "хранилище")}` : alertTitle(a.type);
    default: return name && !alertTitle(a.type).includes(name) ? `${alertTitle(a.type)}: ${name}` : alertTitle(a.type);
  }
}

// alertText — что случилось, из данных алерта; кодов и JSON не показываем.
function alertText(a, s) {
  const reason = pl(a, "reason") || pl(a, "причина");
  switch (a.type) {
    case "BACKUP_FAILED": return reason ? `Копия не снялась: ${reason}` : "";
    case "PREFLIGHT_REFUSED": return reason ? `Копию не начинали: ${reason}` : "";
    case "NO_BACKUP_FOR_DAYS": return pl(a, "была_ли_копия") === false
      ? "Копий этой базы ещё не было, хотя она под защитой." : "Копии по расписанию не появляются.";
    case "LOW_SPACE": return pl(a, "всего")
      ? `Свободно ${fmtBytes(pl(a, "свободно"))} из ${fmtBytes(pl(a, "всего"))} — меньше ${pl(a, "порог_процент")} %.` : "";
    case "INTEGRITY_FAILED":
    case "VERIFY_REGRESSION": return [pl(a, "ключ") ? `Копия ${shortKey(pl(a, "ключ"))}.` : "", reason || ""].filter(Boolean).join(" ");
    case "SELFBACKUP_FAILED": return `${reason ? reason + ". " : ""}Без самобэкапа после потери сервера восстанавливать нечего.`;
    case "SOURCE_NOT_READY": return `${(pl(a, "reasons") || []).join("; ") || "Проверка перед копией не прошла."} Ночная копия упадёт, если не починить.`;
    case "STORAGE_UNREACHABLE": return `${pl(a, "хранилище") ? pl(a, "хранилище") + ": " : ""}${reason || "нет доступа"}. Копиям некуда ложиться.`;
    case "SELFBACKUP_NOT_CONFIGURED": return "После потери сервера восстановить Архикон будет не из чего: ни политик, ни ключей, ни списка копий.";
    case "SCAN_SOURCE_FAILED": return `${pl(a, "provider") ? "Источник «" + pl(a, "provider") + "»: " : ""}${reason || "не читается"}. Новые и пропавшие базы там не будут замечены.`;
    case "COPY_DETECTED": return "Похожа на копию защищаемой базы: копия персональных данных оказалась в новом месте. Нужен ответ — самостоятельная это база или копия.";
    case "FORK_CREATED": return `Восстановлением появилась копия данных${pl(a, "координата") ? ` в ${pl(a, "координата")}` : ""}.`;
    case "DESTRUCTIVE_RESTORE_DONE": return `Копию восстановили поверх базы${pl(a, "координата") ? ` в ${pl(a, "координата")}` : ""}${pl(a, "инициатор") ? `; инициатор — ${pl(a, "инициатор")}` : ""}.`;
    case "OVERWRITE_DETECTED": return pl(a, "что_произошло") || pl(a, "что_проверить") || "";
    case "COORDINATE_DRIFT": return pl(a, "старая") ? `${pl(a, "старая")} → ${pl(a, "новая")}` : "";
    case "COORDINATE_CHANGED": return pl(a, "координата") ? `Новый адрес: ${pl(a, "координата")}` : "";
    // Тексты ротации — в паре с core/alerttext.go (v1.28).
    case "ROTATION_DONE": {
      const names = pl(a, "базы") || [];
      const more = (pl(a, "баз") || 0) - names.length;
      return `Удалено копий с истёкшим сроком: ${pl(a, "удалено") || 0}, освобождено ${fmtBytes(pl(a, "освобождено") || 0)}.` +
        (names.length ? ` Базы: ${names.join(", ")}${more > 0 ? ` и ещё ${more}` : ""}.` : "");
    }
    case "ROTATION_DELETE_FAILED": return `${pl(a, "хранилище") ? pl(a, "хранилище") + ": " : ""}Не удалось удалить файлов копий: ${pl(a, "не_удалено") || 0} — место не освобождается.${reason ? " " + reason : ""}`;
    default: return reason || "";
  }
}

// alertLink — куда идти разбираться.
function alertLink(a, s) {
  const link = (text, href, kind = "secondary") => el("a", { className: `btn ${kind} md`, href }, text);
  switch (a.type) {
    case "COPY_DETECTED": return link("К вопросу о природе", "#/bases", "gov-soft");
    case "LOW_SPACE": return link("К хранилищам", "#/storage");
    case "SELFBACKUP_FAILED":
    case "SELFBACKUP_NOT_CONFIGURED": return link("К настройкам", "#/settings");
    case "STORAGE_UNREACHABLE":
    case "ROTATION_DELETE_FAILED": return link("К хранилищам", "#/storage");
    case "SCAN_SOURCE_FAILED": return link("Где искать базы", "#/settings/scan");
  }
  if (!a.source_ref || !s) return null;
  if (a.type === "BACKUP_FAILED" && needsCredentials(s) && canOperate()) {
    return button("Задать учётку", { size: "md", onclick: () => credentialsForm(s) });
  }
  return link("К базе", routeHash("base", s.native_id), a.severity === "HIGH" && a.class === "OPERATIONAL" ? "primary" : "secondary");
}

// ackAlerts — подтвердить список алертов одним запросом (v1.39). Подтверждение
// группы — не «согласие, что всё хорошо», а «увидел и занимаюсь»; поэтому
// спрашиваем один раз и говорим, сколько их.
async function ackAlerts(list, question) {
  const ids = list.filter((a) => !a.acked_at).map((a) => a.id);
  if (!ids.length) return;
  if (question) {
    const ok = await confirmDialog({ title: question, text: "Отметка одна на всех: «увидел, занимаюсь». Сами алерты остаются в истории.", ok: "Подтвердить" });
    if (!ok) return;
  }
  try {
    const r = await api("/alerts/ack", { method: "POST", body: { ids } });
    toast(`Подтверждено: ${r.acked}`);
  } catch (e) {
    toast(e.message, true);
  }
  App.badgesAt = 0;
  reroute({ soft: true });
}

async function ackAlert(a) {
  try {
    await api(`/alerts/${a.id}/ack`, { method: "POST" });
    toast("Подтверждено");
  } catch (e) {
    toast(e.message, true);
  }
  App.badgesAt = 0;
  reroute({ soft: true });
}
