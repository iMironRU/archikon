"use strict";
// Обзор (§13.3; макеты Main и D-Overview): сводка плитками, затем то, что
// сломано, — красное видно без прокрутки, — что идёт сейчас, и в конце
// хранилища и самобэкап.

async function renderOverview({ soft = false } = {}) {
  if (!soft) render(loading());
  let d;
  try {
    const [sources, pending, unacked, tasks, policies, destinations, selfbackup, points, restores] = await Promise.all([
      api("/sources"), api("/sources/pending-decisions"), api("/alerts?acked=false"), api("/tasks?limit=8"),
      api("/policies"), api("/destinations"), api("/settings/selfbackup"), api("/catalog?restorable=true"),
      api("/restores?limit=10"),
    ]);
    d = { sources, pending, unacked, tasks, policies, destinations, selfbackup, points, restores };
  } catch (e) {
    return handleLoadError(e);
  }
  badgesFrom(d.sources, d.unacked);

  const states = new Map(d.sources.map((s) => [s.native_id, baseState(s)]));
  const stateOf = (s) => states.get(s.native_id);
  const danger = d.sources.filter((s) => stateOf(s).tone === "danger");
  const warn = d.sources.filter((s) => stateOf(s).tone === "warn" && s.status !== "PARKED");
  const newest = newestRestorable(d.points);

  // Пропавшие базы показываются одной карточкой: когда выключен сервер 1С или
  // недоступна СУБД, «пропадают» сразу все базы, и 40 одинаковых карточек
  // прячут настоящую причину. Порог — от трёх: две базы ещё читаются поимённо.
  const lost = danger.filter((s) => s.status === "LOST");
  const restDanger = danger.filter((s) => s.status !== "LOST");
  const lostCard = lost.length >= LOST_GROUP_MIN ? [lostGroupAttention(lost)] : null;

  const attention = [
    ...(lostCard || lost.map((s) => baseAttention(s, stateOf(s), newest.get(s.native_id)))),
    ...restDanger.map((s) => baseAttention(s, stateOf(s), newest.get(s.native_id))),
    ...warn.map((s) => baseAttention(s, stateOf(s), newest.get(s.native_id))),
    ...(d.pending.count ? [natureAttention(d.pending.items[0], d.pending.count)] : []),
    ...selfBackupAttention(d.selfbackup),
    ...storageAttention(d.destinations),
  ];

  const busy = d.tasks.some((t) => t.status === "RUNNING") || d.sources.some((s) => s.queued)
    || d.restores.some((r) => r.status === "RUNNING");
  render(el("div", { className: "screen overview" },
    el("header", { className: "screen-head desk-only" },
      el("h1", {}, "Обзор"),
      summaryPill(danger.length, warn.length + (d.pending.count ? 1 : 0)),
    ),
    overviewTiles(d, danger, warn),
    el("div", { className: "overview-cols" },
      el("section", { className: "section" },
        overline("Требует внимания"),
        attention.length ? attention : allGood(d.sources),
      ),
      el("div", { className: "section-stack" },
        el("section", { className: "section" }, overline("Задачи", parallelismNote(d)), tasksPanel(d.tasks, d.sources, d.restores)),
        el("section", { className: "section" }, overline("Хранилища и самобэкап"),
          storagePanel(d.destinations, d.selfbackup)),
      ),
    ),
  ), { soft });
  scheduleRefresh(busy);
}

// parallelismNote — «идёт N из M, ждут K» (v1.45).
//
// Без этой строки ожидание выглядит как поломка: задача не началась, в списке
// ничего не происходит, а причина — предел политики или занятый сервер СУБД.
function parallelismNote(d) {
  const running = d.tasks.filter((t) => t.status === "RUNNING").length;
  const waiting = d.sources.filter((s) => s.queued).length;
  const limits = (d.policies || []).map((p) => p.max_parallel || 1);
  const limit = limits.length ? Math.max(...limits) : 1;
  if (!running && !waiting) return "";
  const parts = [`идёт ${running} из ${limit}`];
  if (waiting) parts.push(`ждут ${waiting}`);
  return el("span", { className: "overline-note" }, parts.join(" · "));
}

// newestRestorable — свежая восстанавливаемая точка каждой базы.
function newestRestorable(points) {
  const out = new Map();
  for (const p of points) {
    if (!p.restorable) continue;
    const cur = out.get(p.source_ref);
    if (!cur || new Date(p.created_at) > new Date(cur.created_at)) out.set(p.source_ref, p);
  }
  return out;
}

function summaryPill(broken, attention) {
  if (!broken && !attention) return el("span", { className: "summary ok" }, dot("ok"), "Всё в порядке");
  const parts = [];
  if (broken) parts.push(`${broken} ${plural(broken, ["база сломана", "базы сломаны", "баз сломано"])}`);
  if (attention) parts.push(`${attention} ${plural(attention, ["требует", "требуют", "требуют"])} внимания`);
  const tone = broken ? "danger" : "warn";
  return el("span", { className: `summary ${tone}` }, dot(tone), parts.join(" · "));
}

// ── Плитки ────────────────────────────────────────────────────────────────

function tile({ label, value, note = "", noteTone = "", detail = "", tone = "", href }) {
  return el("a", { className: `tile ${tone}`.trim(), href },
    el("span", { className: "tile-label" }, label),
    el("span", { className: "tile-num" }, String(value),
      note ? el("span", { className: `tile-note phone-only ${noteTone}` }, ` · ${note}`) : ""),
    detail ? el("span", { className: `tile-detail desk-only ${noteTone}` }, detail) : "",
  );
}

function overviewTiles(d, danger, warn) {
  const kinds = {};
  for (const s of d.sources) kinds[kindName(s)] = (kinds[kindName(s)] || 0) + 1;
  const kindLine = Object.entries(kinds).sort((a, b) => b[1] - a[1])
    .map(([k, n]) => `${n} ${k === "файловая" ? plural(n, ["файловая", "файловые", "файловых"]) : k}`).join(" · ");

  const prot = d.sources.filter((s) => s.policy_id);
  const brokenProt = danger.filter((s) => s.policy_id).length;
  const warnProt = warn.filter((s) => s.policy_id).length;
  const protParts = [];
  if (brokenProt) protParts.push(`${brokenProt} ${plural(brokenProt, ["сломана", "сломаны", "сломано"])}`);
  if (warnProt) protParts.push(`${warnProt} ${plural(warnProt, ["требует", "требуют", "требуют"])} внимания`);

  const q = d.pending.items?.[0];
  const gov = d.unacked.filter((a) => a.class === "GOVERNANCE").length;

  return el("div", { className: "tiles" },
    tile({ label: "Баз найдено", value: d.sources.length, detail: kindLine || "сканер ещё ничего не нашёл", href: "#/bases" }),
    tile({
      label: "Под защитой", value: prot.length, href: "#/bases",
      note: brokenProt ? protParts[0] : "", noteTone: brokenProt ? "danger" : warnProt ? "warn" : "",
      detail: protParts.join(" · ") || (prot.length ? "все в порядке" : "ни одна база не защищена"),
    }),
    tile({
      label: "Вопрос о природе", value: d.pending.count, tone: d.pending.count ? "warn" : "", href: "#/bases",
      detail: q ? `${q.SourceName} похожа на ${q.LineageName || "другую базу"}` : "вопросов нет",
    }),
    tile({
      label: "Governance-алерты", value: gov, tone: gov ? "gov" : "", href: "#/alerts",
      detail: gov ? `${plural(gov, ["не подтверждён", "не подтверждены", "не подтверждены"])}` : "новых нет",
    }),
  );
}

// ── «Требует внимания» ────────────────────────────────────────────────────

// attentionCard — карточка проблемы: значок, имя, статус словом, что
// случилось и что делать. Клик по карточке — на страницу базы.
function attentionCard({ tone, iconName, title, href, badge, text, actions = [] }) {
  const card = el("div", { className: `acard ${tone}` },
    el("span", { className: "acard-icon" }, icon(iconName, 20)),
    el("div", { className: "acard-body" },
      el("div", { className: "acard-head" },
        href ? el("a", { className: "acard-title", href }, title) : el("span", { className: "acard-title" }, title),
        badge ? pill(badge, tone) : ""),
      text ? el("div", { className: "acard-text" }, text) : "",
    ),
    actions.length ? el("div", { className: "acard-actions" }, ...actions) : "",
  );
  if (href) {
    card.classList.add("tap");
    card.addEventListener("click", (e) => { if (!e.target.closest("button, a")) location.hash = href; });
  }
  return card;
}

function baseAttention(s, st, point) {
  const href = routeHash("base", s.native_id);
  const parts = [st.reason];
  if (st.tone === "danger") {
    parts.push(point
      ? `Последняя проверенная копия — ${fmtShort(point.created_at)} (${fmtBytes(point.size_bytes)}).`
      : "Проверенных копий нет — восстанавливаться не из чего.");
  } else if (s.last_success_at) {
    parts.push(`Последняя копия — ${fmtAgo(s.last_success_at)}.`);
  }

  const actions = [];
  // «Восстановить» у пропавшей базы — неверный совет: восстанавливать некуда,
  // а копии целы. Восстановление живёт в карточке базы, где видно место.
  const lostNow = s.status === "LOST";
  if (canOperate() && st.tone === "danger" && point && !lostNow) {
    actions.push(button("Восстановить", { kind: "primary", onclick: () => restoreDialog(point, s) }));
  } else if (canOperate() && st.tone !== "danger" && needsCredentials(s)) {
    actions.push(button("Задать учётку", { onclick: () => credentialsForm(s) }));
  }
  actions.push(button(st.tone === "danger" ? "Подробнее" : "Открыть", { onclick: () => (location.hash = href) }));

  const iconName = st.tone === "danger" ? "error" : st.word.includes("без копии") ? "clock" : "warning";
  return attentionCard({ tone: st.tone, iconName, title: s.name, href, badge: st.word, text: parts.join(" "), actions });
}

// LOST_GROUP_MIN — с какого числа пропавших баз показывать сводную карточку.
const LOST_GROUP_MIN = 3;

// lostGroupAttention — одна карточка на общую причину «источник не виден».
//
// Оператору нужно не 40 имён, а ответ на два вопроса: «это одна причина или
// сорок?» и «копии от этого не пропали?». Оба ответа здесь; имена — первые
// пять, остальные числом.
function lostGroupAttention(list) {
  const names = list.slice(0, 5).map((s) => s.name);
  const more = list.length - names.length;
  const actions = [];
  if (canOperate()) {
    actions.push(button("Искать снова", { kind: "primary", onclick: async () => {
      try {
        await api("/settings/scan/run", { method: "POST" });
        toast("Ищу базы");
        setTimeout(() => reroute({ soft: true }), 2500);
      } catch (e) { toast(e.message, true); }
    } }));
  }
  actions.push(button("Показать список", { onclick: () => go("bases") }));
  return attentionCard({
    tone: "danger", iconName: "error",
    title: `${list.length} ${plural(list.length, ["база пропала", "базы пропали", "баз пропали"])}`,
    badge: "Пропали",
    text: `${names.join(", ")}${more > 0 ? ` и ещё ${more}` : ""}. `
      + "Сервер больше не видит эти базы: чаще всего выключен сервер 1С или СУБД, "
      + "реже — базу перенесли или переименовали. Копии целы: пропажа источника "
      + "не удаляет ни одной точки, восстановить каждую можно из её карточки.",
    actions,
  });
}

function natureAttention(item, count) {
  const actions = canOperate() ? [
    button("Самостоятельная", { kind: "primary", onclick: () => adoptForm(item) }),
    button("Оставить как есть", { kind: "gov-outline", onclick: () => answerNature(item, "KEEP_PARKED"),
      title: "База останется отложенной копией без защиты; вопрос закроется" }),
    button("Это копия", { kind: "gov-outline", onclick: () => answerNature(item, "REJECT_IGNORE") }),
  ] : [];
  return attentionCard({
    tone: "gov", iconName: "question",
    title: `${item.SourceName} похожа на копию ${item.LineageName || "другой базы"}`,
    href: routeHash("base", item.SourceID),
    text: `Совпадает происхождение данных. Вопрос 1 из ${count}; ответ запомнится.`,
    actions,
  });
}

// selfBackupAttention — без самобэкапа после потери сервера восстанавливать
// нечего (§12.3): это проблема того же ранга, что сломанная база.
function selfBackupAttention(st) {
  const open = button("Настроить", { onclick: () => go("settings") });
  if (!st.destination_id) {
    return [attentionCard({
      tone: "danger", iconName: "error", title: "Самобэкап не настроен", badge: "нет",
      text: "После потери сервера восстановить Архикон будет не из чего: ни политик, ни ключей, ни списка копий.",
      actions: canOperate() ? [open] : [],
    })];
  }
  if (st.last_error && (!st.last_at || new Date(st.last_error_at) > new Date(st.last_at))) {
    return [attentionCard({
      tone: "warn", iconName: "warning", title: "Самобэкап не отработал", badge: "ошибка",
      text: `${st.last_error}${st.last_at ? ` Последний удачный — ${fmtAgo(st.last_at)}.` : " Удачных ещё не было."}`,
      actions: [button("Открыть", { onclick: () => go("settings") })],
    })];
  }
  return [];
}

function storageAttention(destinations) {
  const out = [];
  for (const dst of destinations) {
    const sp = dst.space;
    if (!sp) continue;
    if (sp.error) {
      out.push(attentionCard({
        tone: "warn", iconName: "warning", title: dst.name, badge: "нет доступа",
        text: `Хранилище не отвечает: ${sp.error}. Проверено ${fmtAgo(sp.checked_at)}.`,
        actions: [button("Открыть", { onclick: () => go("storage") })],
      }));
    } else if (!sp.unlimited && sp.total_bytes && sp.free_bytes * 100 < sp.total_bytes * 10) {
      out.push(attentionCard({
        tone: "warn", iconName: "warning", title: dst.name, badge: "мало места",
        text: `Свободно ${fmtBytes(sp.free_bytes)} из ${fmtBytes(sp.total_bytes)}.`,
        actions: [button("Открыть", { onclick: () => go("storage") })],
      }));
    }
  }
  return out;
}

function allGood(sources) {
  const prot = sources.filter((s) => s.policy_id).length;
  return el("div", { className: "acard ok" },
    el("span", { className: "acard-icon" }, icon("check", 20)),
    el("div", { className: "acard-body" },
      el("div", { className: "acard-head" }, el("span", { className: "acard-title" }, "Всё в порядке")),
      el("div", { className: "acard-text" }, prot
        ? `${prot} ${plural(prot, ["база", "базы", "баз"])} под защитой, копии свежие, вопросов нет.`
        : "Проблем нет, но ни одна база ещё не под защитой.")));
}

// ── Задачи ────────────────────────────────────────────────────────────────

// tasksPanel — что идёт, что ждёт очереди, чем кончились последние.
function tasksPanel(tasks, sources, restores = []) {
  const nameOf = (id) => sources.find((s) => s.native_id === id)?.name || id;
  const running = tasks.filter((t) => t.status === "RUNNING");
  const queued = sources.filter((s) => s.queued && s.last_task?.status !== "RUNNING");
  const done = tasks.filter((t) => t.status !== "RUNNING").slice(0, Math.max(2, 6 - running.length - queued.length));

  const rows = [];
  // Идущие восстановления — первыми: при аварии это главное, что идёт.
  for (const r of restores.filter((x) => x.status === "RUNNING")) {
    const pr = r.progress;
    rows.push(el("a", { className: "item task running", href: routeHash("restore", r.id) },
      el("div", { className: "task-line" }, icon("restore", 14, "warn"),
        el("span", { className: "task-name" }, `${r.source_name || "база"} → ${r.target_database || r.target_coordinate}`),
        el("span", { className: "task-right" }, ["восстановление", pr?.percent != null ? `${pr.percent}%` : ""].filter(Boolean).join(" · "))),
      progressBar(pr?.percent ?? 0, "warn"),
      el("div", { className: "task-sub" }, progressText(pr) || "запускается")));
  }
  for (const t of running) {
    const pr = t.progress;
    const right = ["идёт", pr?.percent != null ? `${pr.percent}%` : "",
      pr?.eta_seconds >= 1 ? `~${fmtDuration(pr.eta_seconds * 1000)}` : ""].filter(Boolean).join(" · ");
    const sub = [PHASES[pr?.phase] || "запускается",
      pr?.total_bytes ? `${fmtBytes(pr.done_bytes)} из ${fmtBytes(pr.total_bytes)}` : pr?.done_bytes ? fmtBytes(pr.done_bytes) : "",
      pr?.speed_bps ? fmtSpeed(pr.speed_bps) : "",
      t.started_by === "operator" ? "по требованию" : ""].filter(Boolean).join(" · ");
    rows.push(el("a", { className: "item task running", href: routeHash("base", t.source_id) },
      el("div", { className: "task-line" }, dot("warn"), el("span", { className: "task-name" }, t.source_name || nameOf(t.source_id)),
        el("span", { className: "task-right" }, right)),
      progressBar(pr?.percent ?? 0, "warn"),
      el("div", { className: "task-sub" }, sub)));
  }
  for (const s of queued) {
    rows.push(el("a", { className: "item task", href: routeHash("base", s.native_id) },
      el("div", { className: "task-line" }, dot("neutral"), el("span", { className: "task-name" }, s.name),
        el("span", { className: "task-right" }, "в очереди"))));
  }
  for (const t of done) {
    const ok = t.status === "SUCCESS";
    const when = fmtAgo(t.ended_at || t.started_at);
    const right = ok
      ? ["снята", when, t.size_bytes ? fmtBytes(t.size_bytes) : ""].filter(Boolean).join(" · ")
      : `упала · ${t.error || "без причины"}`;
    rows.push(el("a", { className: "item task", href: routeHash("base", t.source_id) },
      el("div", { className: "task-line" }, dot(ok ? "ok" : "danger"),
        el("span", { className: "task-name" }, t.source_name || nameOf(t.source_id)),
        el("span", { className: `task-right ${ok ? "" : "danger"}`.trim(), title: right }, right))));
  }
  if (!rows.length) return el("div", { className: "list" }, el("div", { className: "item muted" }, "Задач ещё не было."));
  return el("div", { className: "list" }, ...rows);
}

// ── Хранилища и самобэкап ─────────────────────────────────────────────────

function spaceLine(dst) {
  const sp = dst.space;
  const speed = dst.throttle_now_bps ? ` · сейчас ${fmtMbps(dst.throttle_now_bps)}` : "";
  if (!sp) return { text: "место ещё не замерено" + speed };
  if (sp.error) return { text: "нет доступа", tone: "danger" };
  if (sp.unlimited) return { text: "без квоты" + speed };
  const used = sp.total_bytes - sp.free_bytes;
  const pct = Math.round((used * 100) / sp.total_bytes);
  const freePct = 100 - pct;
  const tone = freePct < 10 ? "danger" : freePct < 20 ? "warn" : "ok";
  // Папка и SFTP знают место на диске; у квоты — «занято из».
  const text = (dst.plugin_type === "local" || dst.plugin_type === "sftp") && !dst.endpoint?.quota_bytes
    ? `свободно ${fmtBytes(sp.free_bytes)}`
    : `${fmtBytes(used)} из ${fmtBytes(sp.total_bytes)}`;
  return { text: text + speed, pct, tone };
}

function storagePanel(destinations, sb) {
  const rows = [];
  for (const dst of destinations) {
    const line = spaceLine(dst);
    rows.push(el("a", { className: "store-row", href: "#/storage" },
      el("div", { className: "store-line" },
        icon(storageIcon(dst.plugin_type), 16, "muted"),
        el("span", { className: "store-name" }, dst.name),
        el("span", { className: `store-right ${line.tone === "danger" ? "danger" : ""}`.trim() }, line.text)),
      line.pct != null ? progressBar(line.pct, line.tone) : ""));
  }
  if (!destinations.length) rows.push(el("div", { className: "store-row muted" }, "Хранилищ нет — копиям некуда ложиться."));

  // Самобэкап — отдельной строкой под чертой: это копия самого Архикона.
  const configured = !!sb.destination_id;
  const failing = sb.last_error && (!sb.last_at || new Date(sb.last_error_at) > new Date(sb.last_at));
  const right = !configured ? "не настроен"
    : sb.running ? "идёт сейчас"
    : sb.last_at ? [fmtShort(sb.last_at), sb.stored?.[0]?.size_bytes ? fmtBytes(sb.stored[0].size_bytes) : ""].filter(Boolean).join(" · ")
    : "ещё не было";
  rows.push(el("a", { className: "store-row selfbackup", href: "#/settings" },
    el("div", { className: "store-line" },
      icon(configured && !failing ? "check" : configured ? "warning" : "error", 16,
        configured && !failing ? "ok" : configured ? "warn" : "danger"),
      el("span", { className: "store-name" }, configured ? `Самобэкап · раз в ${fmtEvery(sb.every)}` : "Самобэкап"),
      el("span", { className: `store-right ${configured ? "" : "danger"}`.trim() }, right))));
  return el("div", { className: "card store" }, ...rows);
}
