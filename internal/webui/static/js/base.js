"use strict";
// Страница базы (макеты M-Base и D-Base): что с ней, как защищена, как
// Архикон до неё достаёт, какие копии есть и чем кончались задачи. Отсюда же
// — восстановление, снять сейчас, сменить политику, снять с защиты.

async function renderBase(id, { soft = false } = {}) {
  if (!soft) render(loading());
  let d;
  try {
    const q = encodeURIComponent(id);
    const [sources, policies, destinations, points, tasks, alerts, pending] = await Promise.all([
      api("/sources"), api("/policies"), api("/destinations"), api(`/catalog?source_id=${q}`),
      api(`/tasks?source_id=${q}&limit=20`), api(`/alerts?source_id=${q}`), api("/sources/pending-decisions"),
    ]);
    d = { sources, policies, destinations, points, tasks, alerts, pending };
  } catch (e) {
    return handleLoadError(e);
  }

  const s = d.sources.find((x) => x.native_id === id);
  if (!s) {
    render(el("div", { className: "screen" },
      backLink(),
      emptyState("Такой базы нет", "Архикон не знает базу с этим адресом: возможно, ссылка устарела.", "database")), { soft });
    return;
  }

  // Пропавшая файловая база могла просто переехать: скан завёл новый источник,
  // а этот остался LOST. Показываем кандидатов — решает человек (v1.42).
  let moves = [];
  if (s.status === "LOST") {
    try { moves = await api(`/sources/${encodeURIComponent(id)}/move-candidates`); } catch { moves = []; }
  }

  const st = baseState(s);
  const policy = policyOf(d.policies, s);
  const points = [...d.points].sort((a, b) => new Date(b.created_at) - new Date(a.created_at));
  const newest = points.find((p) => p.restorable);
  const question = d.pending.items?.find((it) => it.SourceID === s.native_id);

  const view = el("div", { className: "screen base-page" },
    backLink(s),
    baseHeader(s, st, policy, newest),
    whatHappened(s, st, newest),
    question ? natureCard(question, d.pending.count, d.sources) : "",
    moves.length ? movePanel(s, moves) : "",
    whatIsIt(s, points),
    el("div", { className: "base-grid" },
      protectionPanel(s, st, policy, d.destinations, points),
      accessPanel(s),
    ),
    copiesSection(s, points),
    tasksSection(d.tasks),
    alertsSection(d.alerts),
    // На телефоне «снять с защиты» — в самом низу, подальше от пальца (M-Base).
    s.policy_id && canOperate() ? el("div", { className: "page-foot phone-only" },
      button("Снять с защиты…", { kind: "danger-outline", onclick: () => unprotect(s, points) })) : "",
  );
  // Восстановление — внизу экрана телефона, когда база сломана (M-Base).
  if (st.tone === "danger" && newest && canOperate()) {
    view.append(el("div", { className: "sticky-action phone-only" },
      button(`Восстановить из копии ${hhmm(new Date(newest.created_at))}`, {
        kind: "primary", size: "big", onclick: () => restoreDialog(newest, s),
      })));
    view.classList.add("has-sticky");
  }
  render(view, { soft });
  scheduleRefresh(s.queued || st.running);
}

function backLink(s) {
  return el("nav", { className: "crumbs" },
    el("a", { href: "#/bases", className: "back", ariaLabel: "Назад к списку баз" }, icon("back", 20), "Базы"),
    s ? el("span", { className: "crumb-sep desk-only" }, "›") : "",
    s ? el("span", { className: "crumb-here desk-only" }, s.name) : "",
    s?.data_category === "PDN" ? el("span", { className: "tag-pdn big phone-only" }, "ПЕРС. ДАННЫЕ") : "",
  );
}

function baseHeader(s, st, policy, newest) {
  const place = placeOf(s);
  const actions = [];
  if (canOperate()) {
    if (s.policy_id && s.status === "OK" && !st.running && !s.queued) {
      actions.push(button("Снять сейчас", { onclick: () => backupNow(s) }));
    }
    if (s.policy_id) actions.push(button("Сменить политику", { onclick: () => protectForm(s) }));
    else if (canProtect(s)) actions.push(button("Взять под защиту", { onclick: () => protectForm(s) }));
    if (newest) {
      actions.push(el("button", {
        type: "button", className: `btn ${st.tone === "danger" ? "primary" : "soft"}`,
        onclick: () => restoreDialog(newest, s),
      }, icon("restore", 18), "Восстановить"));
    }
  }
  const statePill = el("span", { className: `pill ${st.running ? "neutral" : st.tone} lg` },
    dot(st.running ? "warn" : st.tone), st.running ? runningWords(s) : st.word);

  return el("header", { className: "base-head" },
    el("div", { className: "base-title" },
      el("h1", {}, s.name),
      el("div", { className: "base-pills" },
        statePill,
        s.data_category === "PDN" ? el("span", { className: "tag-pdn big desk-only" }, "ПЕРС. ДАННЫЕ") : "",
        el("span", { className: "muted-2" }, `${roleTitle(s.role)} · ${kindName(s)}`)),
      el("div", { className: "base-place", title: s.coordinate },
        place.db ? `${place.server} → ${place.db}` : place.short),
    ),
    actions.length ? el("div", { className: "head-actions desk-only" }, ...actions) : "",
  );
}

function runningWords(s) {
  const pr = s.last_task?.progress;
  return `Идёт копия${pr?.percent != null ? ` · ${pr.percent}%` : ""}`;
}

// whatHappened — красная или жёлтая плашка: что случилось и есть ли из чего
// восстановиться. Для здоровой базы её нет.
function whatHappened(s, st, newest) {
  if (st.tone !== "danger" && st.tone !== "warn") return "";
  if (s.status === "PARKED") return "";
  const lines = [el("div", { className: "banner-text" }, st.reason)];
  if (st.tone === "danger") {
    lines.push(el("div", { className: "banner-sub" }, newest
      ? ["Последняя ", el("b", {}, "проверенная"), ` копия — ${fmtShort(newest.created_at)} · ${fmtBytes(newest.size_bytes)}. Из неё можно восстановиться.`]
      : "Проверенных копий нет — восстанавливаться не из чего."));
  } else if (s.last_success_at) {
    lines.push(el("div", { className: "banner-sub" }, `Последняя копия — ${fmtAgo(s.last_success_at)}.`));
  }
  return el("section", { className: `banner ${st.tone}` },
    icon(st.tone === "danger" ? "error" : "warning", 22),
    el("div", { className: "banner-body" },
      el("div", { className: "banner-title" }, st.tone === "danger" ? "Что случилось" : st.word),
      ...lines));
}

// keepWhy — почему точка хранится: подсказка к строке хранения (v1.46).
// Оператор видит «хранится до 1 мая», но не видит, какой слот её держит.
function keepWhy(p) {
  if (p.keep_reason) return p.keep_reason;
  if (p.artifact_state !== "ALIVE") return "точка вне окна хранения: ждёт удаления";
  return "";
}

// movePanel — «похоже, база переехала»: отпечаток совпал, но путь другой.
//
// Связывать автоматически нельзя: две базы одной конфигурации — обычное дело, и
// ошибка склеит историю двух разных баз. Поэтому — кнопка и объяснение, что
// именно произойдёт.
function movePanel(s, moves) {
  const rows = moves.map((c) => el("div", { className: "item" },
    el("span", { className: "grow" },
      el("span", { className: "item-title" }, c.name),
      el("span", { className: "item-sub mono" }, c.coordinate),
      el("span", { className: "item-sub muted" },
        [c.size_bytes ? fmtBytes(c.size_bytes) : "",
          c.size_delta ? `отличие ${c.size_delta > 0 ? "+" : ""}${fmtBytes(Math.abs(c.size_delta))}` : "размер тот же"]
          .filter(Boolean).join(" · "))),
    button("Это та же база", { kind: "primary", size: "sm", onclick: () => rebind(s, c) })));

  return panel("Похоже, база переехала", el("span", { className: "muted" }, "отпечаток совпал"),
    el("div", { className: "hint" },
      "Конфигурация и версия совпадают с базой по другому пути. Если это она — свяжите: "
      + "копии и история останутся за этой базой, а дубль уйдёт из списков."),
    el("div", { className: "list" }, ...rows));
}

async function rebind(s, cand) {
  const ok = await confirmDialog({
    title: `Связать «${s.name}» с базой по пути ${cand.coordinate}?`,
    text: "Эта база получит новый адрес. Все копии и история останутся у неё, а вторая запись уйдёт в архив.",
    ok: "Связать",
  });
  if (!ok) return;
  try {
    const r = await api(`/sources/${encodeURIComponent(s.native_id)}/rebind`, {
      method: "POST", body: { target_id: cand.source_id },
    });
    toast(`Связано: ${r.coordinate}`);
    reroute({ soft: false });
  } catch (e) { toast(e.message, true); }
}

// whatIsIt — «что за база» (v1.38): конфигурация, размер, как снята последняя
// проверка восстановления. Оператор видит «Колос» и не знает, что это
// «Силуэт», а через месяц не помнит, читали ли копию вообще.
function whatIsIt(s, points) {
  const cfg = s.configuration;
  const cfgText = cfg && cfg.name
    ? `${cfg.name}${cfg.version ? " " + cfg.version : ""}`
    : el("span", { className: "muted" }, s.type === "FILE" ? "не прочитана" : "—");

  const alive = points.filter((p) => p.artifact_state === "ALIVE");
  const verified = alive.map((p) => p.last_deep_verify_at).filter(Boolean)
    .sort((a, b) => new Date(b) - new Date(a))[0];

  // Размер файловой базы — по файлу 1Cv8.1CD; у клиент-серверной он живёт
  // в СУБД, и придумывать его по каталогу нельзя.
  const size = s.size_bytes ? fmtBytes(s.size_bytes) : el("span", { className: "muted" }, "—");

  return panel("Что за база", null,
    kv(["Конфигурация", cfgText],
      ["Размер", size],
      ["Тип", kindTitle(s)],
      ["Расположение", el("span", { className: "mono" }, s.coordinate)],
      ["Проверка восстановления", verified
        ? `последняя — ${fmtShort(verified)}`
        : el("span", { className: "muted" }, alive.length ? "копии ни разу не проверялись" : "проверять пока нечего")]),
    // Подсказка только там, где она что-то объясняет: пустая конфигурация у
    // файловой базы — это либо нет помощника, либо база занята 1С.
    s.type === "FILE" && !(cfg && cfg.name)
      ? el("div", { className: "hint" }, "Конфигурацию читает помощник archikon-1cdinfo; если его нет в поставке или база открыта монопольно, поле остаётся пустым.")
      : "");
}

// ── Панели «Защита» и «Доступ» ────────────────────────────────────────────

function panel(title, right, ...body) {
  return el("section", { className: "panel" },
    el("div", { className: "panel-head" }, el("h2", {}, title), right || ""),
    ...body);
}

function kv(...pairs) {
  const dl = el("dl", { className: "kv" });
  for (const [k, v] of pairs) {
    if (v === null || v === undefined || v === "") continue;
    dl.append(el("dt", {}, k), el("dd", {}, v));
  }
  return dl;
}

function protectionPanel(s, st, policy, destinations, points) {
  if (!s.policy_id) {
    const why = s.role === "COPY"
      ? "Это копия другой базы: под защиту её берут, только признав самостоятельной."
      : "Копии не снимаются. Назначьте политику — расписание, способ и срок хранения.";
    return panel("Защита", el("span", { className: "muted" }, "без защиты"),
      el("div", { className: "panel-text" }, why),
      canOperate() && canProtect(s)
        ? el("div", { className: "panel-actions" }, button("Взять под защиту", { kind: "primary", onclick: () => protectForm(s) }))
        : "");
  }

  const destNames = (policy?.destinations || [])
    .map((id) => destinations.find((x) => x.id === id)?.name || id).join(", ");
  let next = "—";
  if (st.tone === "danger") next = el("span", { className: "warn-text" }, `не снимется — база ${st.word.toLowerCase()}`);
  else if (st.running) next = "идёт сейчас";
  else if (s.queued) next = "в очереди по требованию";
  else if (s.next_run_at) next = new Date(s.next_run_at) <= new Date() ? "на ближайшем тике" : fmtShort(s.next_run_at);

  const actions = [];
  if (canOperate()) {
    if (s.status === "OK" && !st.running && !s.queued) {
      actions.push(button("Снять сейчас", { onclick: () => backupNow(s) }));
    }
    actions.push(button("Сменить политику", { onclick: () => protectForm(s) }));
  }
  return panel("Защита", el("span", { className: "ok-text" }, "под защитой"),
    kv(
      ["Политика", policy ? [el("a", { href: "#/policies" }, policy.name), ` · версия ${policy.version}`] : s.policy_id],
      ["Способ", policy ? methodWords(policy.method_class) : ""],
      ["Расписание", policy ? humanCron(policy.cron_schedule, policy.timezone) : ""],
      ["Хранение", policy ? retentionWords(policy) : ""],
      ["Хранилище", destNames || "не задано"],
      ["Следующая копия", next],
    ),
    actions.length ? el("div", { className: "panel-actions phone-only" }, ...actions) : "",
    canOperate() ? el("div", { className: "panel-actions end desk-only" },
      button("Снять с защиты…", { kind: "danger-outline", size: "md", onclick: () => unprotect(s, points) })) : "",
  );
}

// accessPanel — как Архикон достаёт базу: учётка бэкапа, папка для копии,
// утилиты. Учётку API не показывает — только факт, что задана (мастер §14).
function accessPanel(s) {
  // Проверка — то же, с чего начинается задача копии (probe стратегии), но
  // без копии: проблему видно до ночи, а не по упавшей задаче (v1.13).
  // Итог последней проверки — сразу, без кнопки: фоновая самопроверка
  // проходит раз в час (v1.18).
  const result = el("div", { className: "check-result", hidden: true });
  const known = readinessLine(s);
  if (known) {
    result.hidden = false;
    result.className = `check-result ${known.tone}`;
    result.replaceChildren(icon(known.tone === "ok" ? "check" : "warning", 16), known.text);
  }
  const file = s.type === "FILE";
  const check = async (btn) => {
    btn.disabled = true;
    result.hidden = false;
    result.className = "check-result";
    result.textContent = file ? "проверяю, можно ли снять копию…" : "проверяю подключение…";
    try {
      const r = await api(`/sources/${s.native_id}/check`, { method: "POST" });
      result.className = `check-result ${r.ok ? "ok" : "warn"}`;
      result.replaceChildren(icon(r.ok ? "check" : "warning", 16),
        r.ok ? (file ? `копию снять можно · ${r.method}` : `подключение есть · ${r.method}`) : (r.reasons || []).join("; ") || r.status);
    } catch (e) {
      result.className = "check-result danger";
      result.textContent = e.message;
    }
    btn.disabled = false;
  };

  if (file) {
    const checkBtn = button("Проверить", { kind: "outline", size: "md" });
    checkBtn.onclick = () => check(checkBtn);
    return panel("Где лежит", null,
      kv(["Каталог", el("span", { className: "mono" }, s.coordinate)],
        ["Способ копии", "снимок тома (VSS): база не останавливается; нужны права администратора — Архикон работает службой"]),
      result,
      canOperate() ? el("div", { className: "panel-actions wrap" }, checkBtn) : "");
  }

  const ms = s.method_settings || {};

  const creds = s.has_credentials
    ? el("span", { className: "with-icon" }, icon("check", 16, "ok"), "задана · пароль скрыт")
    : el("span", { className: "with-icon warn-text" }, icon("warning", 16), "не задана — копию снять нельзя");
  const rows = [];
  if (s.db) rows.push(...dbRows(s.db));
  rows.push(["Учётка бэкапа", creds]);
  if (s.engine === "MSSQL") {
    rows.push(["Папка для копии", ms.staging
      ? el("span", { className: "mono" }, `${ms.staging.sql_server_path} → ${ms.staging.local_path}`)
      : "SQL Server на этой машине — не нужна"]);
    rows.push(["Сжатие", ms.compression ? "включено" : "выключено"]);
  } else if (s.engine === "POSTGRESQL") {
    rows.push(["Утилиты", ms.pg_bin_dir ? el("span", { className: "mono" }, ms.pg_bin_dir) : "pg_dump из PATH"]);
  }

  const actions = [];
  if (canOperate()) {
    actions.push(button(s.has_credentials ? "Изменить" : "Задать учётку",
      { kind: s.has_credentials ? "secondary" : "primary", size: "md", onclick: () => accessForm(s) }));
    const checkBtn = button("Проверить подключение", { kind: "outline", size: "md" });
    checkBtn.onclick = () => check(checkBtn);
    actions.push(checkBtn);
  }
  return panel("Доступ к СУБД", null, kv(...rows), result,
    actions.length ? el("div", { className: "panel-actions wrap" }, ...actions) : "");
}

// dbRows — «где сервер СУБД и почему именно там» (v1.33).
//
// В схеме «машина Архикона ≠ сервер приложений ≠ сервер СУБД» адрес в реестре
// кластера может быть локальным для чужой машины. Оператору нужен не только
// итоговый адрес, но и откуда он взялся: иначе «нет соединения» не отличить от
// неверного адреса.
const DB_KIND = {
  APP_SERVER: "локальный адрес сервера приложений 1С → его хост",
  ALIAS: "задан в «Настройки → Связь с СУБД»",
  AS_IS: "как записала 1С",
};

function dbRows(db) {
  const resolved = el("span", { className: "mono" }, db.resolved || "—");
  const rows = [["Адрес СУБД", resolved]];
  if (db.observed && db.observed !== db.resolved) {
    rows.push(["В реестре 1С", el("span", { className: "mono muted" }, db.observed)]);
  }
  if (db.kind) rows.push(["Как получен", DB_KIND[db.kind] || db.kind]);
  if (db.alias) rows.push(["Алиас", el("span", { className: "mono" }, db.alias)]);
  if (db.app_server) rows.push(["Сервер приложений", el("span", { className: "mono" }, db.app_server)]);
  if (db.problem) rows.push(["Проблема", el("span", { className: "warn-text" }, db.problem)]);
  return rows;
}

// unprotect — снять с защиты с ценой до кнопки: что будет с уже снятыми копиями.
async function unprotect(s, points = []) {
  // Отрыв (мастер §10.5, v1.25): копии истекают по календарю своей схемы,
  // последняя проверенная (нет — последняя живая) остаётся закреплённой.
  const alive = points.filter((p) => p.artifact_state === "ALIVE");
  const byNew = [...alive].sort((a, b) => new Date(b.created_at) - new Date(a.created_at));
  const keep = byNew.find((p) => p.pinned) || byNew.find((p) => p.trust_status === "CONFIRMED") || byNew[0];
  const until = alive.filter((p) => p !== keep && !p.pinned).map((p) => p.keep_until).filter(Boolean).sort().pop();
  const ok = await confirmDialog({
    title: `Снять ${s.name} с защиты?`,
    text: `Новых копий не будет. ${alive.length
      ? [alive.length > 1 ? `Снятые копии истекут по своей схеме${until ? `, последняя — ${fmtDate(until)}` : ""}.` : "",
         `Копия от ${fmtDate(keep.created_at)} останется закреплённой — бессрочно; закрепление можно снять в списке копий.`].filter(Boolean).join(" ")
      : "Снятых копий у базы нет."}`,
    ok: "Снять с защиты", danger: true,
  });
  if (!ok) return;
  try {
    await api(`/sources/${s.native_id}/protection`, { method: "DELETE" });
    toast(`${s.name} снята с защиты`);
  } catch (e) {
    toast(e.message, true);
  }
  reroute({ soft: true });
}

// ── Копии, задачи, алерты базы ────────────────────────────────────────────

const KEEP_WORDS = (p) => [p.pinned && "бессрочно, закреплена", p.keep?.monthly && "месячная", p.keep?.weekly && "недельная",
  !p.pinned && p.retention_frozen && "база снята с защиты"].filter(Boolean);

// pinToggle — закрепить копию как постоянный архив или снять закрепление
// (мастер §10.5, v1.25).
function pinToggle(p) {
  if (!canOperate() || p.artifact_state !== "ALIVE") return "";
  return el("button", { type: "button", className: "link-btn", onclick: async () => {
    if (p.pinned) {
      const ok = await confirmDialog({
        title: "Снять закрепление?",
        text: p.retention_frozen ? "База снята с защиты: копия истечёт по своей схеме, и её файл будет удалён." : "Копия вернётся под ротацию политики.",
        ok: "Снять", danger: true,
      });
      if (!ok) return;
    }
    try {
      await api(`/points/${p.id}/pin`, { method: "PUT", body: { pinned: !p.pinned } });
      toast(p.pinned ? "Закрепление снято" : "Копия закреплена — хранится бессрочно");
      reroute({ soft: true });
    } catch (e) { toast(e.message, true); }
  } }, p.pinned ? "открепить" : "закрепить");
}

function pointAction(p, size, s) {
  if (!canOperate()) return "";
  if (p.restorable) return button("Восстановить", { kind: "soft", size, onclick: () => restoreDialog(p, s) });
  if (p.artifact_state === "ALIVE") {
    return button(pointState(p).failed ? "Проверить снова" : "Проверить сейчас", { kind: "outline", size, onclick: () => verifyNow(p) });
  }
  return "";
}

function copiesSection(s, points) {
  const alive = points.filter((p) => p.artifact_state === "ALIVE").length;
  const head = overline(`Копии базы · ${alive} ${plural(alive, ["точка", "точки", "точек"])}`);
  if (!points.length) {
    return el("section", { className: "section" }, head,
      emptyState("Копий ещё нет", s.policy_id ? "Первая появится по расписанию или по кнопке «Снять сейчас»." : "База не под защитой — копии не снимаются.", "copies"));
  }

  const LIMIT = 6;
  let expanded = points.length <= LIMIT;
  const phone = el("div", { className: "list phone-only" });
  const tbody = el("tbody");
  const more = el("button", { type: "button", className: "list-more" });
  const draw = () => {
    const shown = expanded ? points : points.slice(0, LIMIT);
    phone.replaceChildren(...shown.map((p) => {
      const ps = pointState(p);
      const keep = KEEP_WORDS(p);
      return el("div", { className: "item" },
        dot(ps.tone, true),
        el("span", { className: "grow" },
          el("span", { className: "item-title" }, `${fmtShort(p.created_at)} · ${fmtBytes(p.size_bytes)}`),
          el("span", {
            className: `item-sub ${ps.tone}-text`,
            title: keepWhy(p),
          }, ps.long
            + (keep.length ? ` · ${keep.join(", ")}` : "")
            + (p.snapshot_mode && !p.snapshot_paused ? " · без паузы записи" : "")),
          pinToggle(p)),
        pointAction(p, "sm", s));
    }));
    tbody.replaceChildren(...shown.map((p) => {
      const ps = pointState(p);
      return el("tr", {},
        el("td", {}, fmtShort(p.created_at)),
        el("td", {}, methodShort(p.class)),
        el("td", { className: "num" }, fmtBytes(p.size_bytes)),
        el("td", {}, statusText(ps.word, ps.tone)),
        el("td", { className: "muted" }, [p.keep_until ? `до ${fmtDate(p.keep_until)}` : "", ...KEEP_WORDS(p)].filter(Boolean).join(" · ") || "—",
          " ", pinToggle(p)),
        el("td", { className: "act" }, pointAction(p, "sm", s)));
    }));
    more.hidden = expanded;
    more.textContent = `Показать все ${points.length}`;
  };
  more.onclick = () => { expanded = true; draw(); };
  draw();

  return el("section", { className: "section" }, head, phone,
    el("div", { className: "table-wrap desk-only" }, el("table", { className: "table" },
      el("thead", {}, el("tr", {}, ...["Снята", "Способ", "Размер", "Проверка", "Хранится", ""].map((h, i) =>
        el("th", { className: i === 2 ? "num" : i === 5 ? "act" : "" }, h)))),
      tbody)),
    more);
}

const STARTED_BY = { operator: "по требованию", schedule: "по расписанию" };

function tasksSection(tasks) {
  const head = overline("История задач");
  if (!tasks.length) return el("section", { className: "section" }, head, el("div", { className: "list" }, el("div", { className: "item muted" }, "Задач ещё не было.")));

  const took = (t) => (t.ended_at ? fmtDuration(new Date(t.ended_at) - new Date(t.started_at)) : "");
  const tone = (t) => ({ SUCCESS: "ok", FAILED: "danger", RUNNING: "warn" }[t.status] || "neutral");
  const word = (t) => ({ SUCCESS: "снята", FAILED: "упала", RUNNING: "идёт" }[t.status] || t.status);
  const phoneSub = (t) => t.status === "SUCCESS" ? `снята за ${took(t)}${t.size_bytes ? ` · ${fmtBytes(t.size_bytes)}` : ""}`
    : t.status === "FAILED" ? `упала через ${took(t) || "—"}: ${t.error || "без причины"}`
    : `идёт · ${progressText(t.progress) || "запускается"}`;

  return el("section", { className: "section" }, head,
    el("div", { className: "list phone-only" }, ...tasks.map((t) => el("div", { className: "item" },
      dot(tone(t), true),
      el("span", { className: "grow" },
        el("span", { className: "item-title" }, `${fmtShort(t.started_at)} · ${STARTED_BY[t.started_by] || t.started_by}`),
        el("span", { className: `item-sub ${t.status === "FAILED" ? "danger-text" : ""}`.trim() }, phoneSub(t)))))),
    el("div", { className: "table-wrap desk-only" }, el("table", { className: "table" },
      el("thead", {}, el("tr", {}, ...["Время", "Запуск", "Итог", "Длительность", "Размер", "Причина отказа"].map((h, i) =>
        el("th", { className: i === 3 || i === 4 ? "num" : "" }, h)))),
      el("tbody", {}, ...tasks.map((t) => el("tr", {},
        el("td", {}, fmtShort(t.started_at)),
        el("td", {}, STARTED_BY[t.started_by] || t.started_by),
        el("td", {}, statusText(t.status === "RUNNING" && t.progress ? `идёт · ${t.progress.percent ?? "…"}%` : word(t), tone(t))),
        el("td", { className: "num" }, took(t) || "—"),
        el("td", { className: "num" }, t.size_bytes ? fmtBytes(t.size_bytes) : "—"),
        el("td", { className: t.error ? "danger-text wrap" : "muted" }, t.error || "—")))))),
  );
}

function alertsSection(alerts) {
  if (!alerts.length) return "";
  return el("section", { className: "section" }, overline("Алерты по базе"),
    el("div", { className: "list" }, ...alerts.slice(0, 10).map(alertRow)));
}

// alertRow — алерт строкой: что, когда, насколько важно, подтверждён ли.
function alertRow(a) {
  const gov = a.class === "GOVERNANCE";
  const tone = gov ? "gov" : { HIGH: "danger", MEDIUM: "warn" }[a.severity] || "neutral";
  const ack = canOperate() && !a.acked_at
    ? button("Увидел", { kind: "outline", size: "sm", title: "Подтвердить: увидел, занимаюсь", onclick: async () => {
        try {
          await api(`/alerts/${a.id}/ack`, { method: "POST" });
          toast("Алерт подтверждён");
        } catch (e) { toast(e.message, true); }
        reroute({ soft: true });
      } })
    : "";
  return el("div", { className: "item" },
    el("span", { className: `${tone}-text` }, icon(gov ? "info" : tone === "danger" ? "error" : "warning", 18)),
    el("span", { className: "grow" },
      el("span", { className: "item-title" }, alertTitle(a.type)),
      el("span", { className: "item-sub" }, [fmtShort(a.created_at), gov ? "governance" : severityWord(a.severity),
        a.acked_at ? `подтвердил ${a.acked_by}` : "не подтверждён"].join(" · "))),
    ack);
}
