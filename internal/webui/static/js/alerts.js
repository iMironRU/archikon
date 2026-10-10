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
  draw();
  view.append(el("div", { className: "toolbar" }, chips), results);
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
    out.push(el("section", { className: "section" }, overline("Операционные"), ...ops.map((a) => alertCard(a, sources))));
  }
  if (info.length) {
    out.push(el("section", { className: "section" }, overline("Для сведения"), ...info.map((a) => alertCard(a, sources))));
  }
  return out;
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
