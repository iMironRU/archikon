"use strict";
// Базы — список (макеты M-Bases и D-Bases): вопрос о природе сверху, поиск и
// фильтры, проблемные и давно без копии — первыми. На телефоне — строки, на
// десктопе — таблица с действием в строке.

// Фильтры живут между перерисовками: самообновление не сбрасывает поиск.
const BaseFilters = { q: "", state: "all", kind: "" };

async function renderBases({ soft = false } = {}) {
  if (!soft) render(loading("Базы"));
  let d;
  try {
    const [sources, pending, policies, points, unacked, scan] = await Promise.all([
      api("/sources"), api("/sources/pending-decisions"), api("/policies"),
      api("/catalog?restorable=true"), api("/alerts?acked=false"), api("/settings/scan").catch(() => null),
    ]);
    d = { sources, pending, policies, points, unacked, scan };
  } catch (e) {
    return handleLoadError(e);
  }
  badgesFrom(d.sources, d.unacked);

  const ctx = {
    newest: newestRestorable(d.points),
    policyOf: (s) => policyOf(d.policies, s),
    states: new Map(d.sources.map((s) => [s.native_id, baseState(s)])),
  };
  const rows = [...d.sources].sort((a, b) => compareBases(a, b, ctx));

  const meta = [`${d.sources.length} ${plural(d.sources.length, ["найдена", "найдено", "найдено"])}`,
    `${d.sources.filter((s) => s.policy_id).length} под защитой`];
  if (d.scan?.enabled === false) meta.push("сканер выключен");
  else if (d.scan?.last_run_at) meta.push(`сканер проверял ${fmtAgo(d.scan.last_run_at)}`);

  const view = el("div", { className: "screen bases" }, screenHead("Базы", meta.join(" · ")));
  if (d.pending.count) view.append(natureCard(d.pending.items[0], d.pending.count, d.sources));

  if (!d.sources.length) {
    view.append(emptyState("Баз пока нет", d.scan?.enabled === false
      ? "Сканер выключен: задайте серверы СУБД и каталоги в переменных ARCHIKON_SCAN_* окружения службы."
      : `Их находит сканер${d.scan?.every ? ` раз в ${fmtEvery(d.scan.every)}` : ""}. Проверьте, что серверы СУБД и каталоги указаны в настройках службы.`,
      "database"));
    render(view, { soft });
    scheduleRefresh(false);
    return;
  }

  // Массовый приём (v1.34): по одной базе — 44 формы, пачкой — один отчёт.
  const protectable = d.sources.filter((s) => canProtect(s)).length;
  if (canOperate() && protectable > 1) {
    view.append(el("div", { className: "side-actions" },
      button(`Принять базы под защиту (${protectable})`, { kind: "outline", size: "md", onclick: () => go("protect") })));
  }

  const results = el("div", { className: "results" });
  const fill = () => results.replaceChildren(...basesResults(rows, ctx));
  view.append(basesToolbar(d.sources, ctx, fill), results);
  fill();
  render(view, { soft });
  scheduleRefresh(d.sources.some((s) => s.queued || s.last_task?.status === "RUNNING"));
}

function policyOf(policies, s) {
  if (!s.policy_id) return null;
  return policies.find((p) => p.id === s.policy_id && p.version === s.policy_version)
    || policies.find((p) => p.id === s.policy_id) || null;
}

// compareBases — проблемные первыми, среди равных — дольше всех без копии.
function compareBases(a, b, ctx) {
  const ra = ctx.states.get(a.native_id).rank, rb = ctx.states.get(b.native_id).rank;
  if (ra !== rb) return ra - rb;
  const ta = a.last_success_at ? new Date(a.last_success_at).getTime() : 0;
  const tb = b.last_success_at ? new Date(b.last_success_at).getTime() : 0;
  if (ta !== tb) return ta - tb;
  return a.name.localeCompare(b.name, "ru");
}

const BASE_STATE_FILTERS = {
  all: ["Все", () => true],
  problem: ["Проблемные", (s, st) => st.tone === "danger" || st.tone === "warn"],
  unprotected: ["Без защиты", (s) => !s.policy_id],
};
const BASE_KIND_FILTERS = {
  MSSQL: ["MS SQL", (s) => s.type === "CLIENT_SERVER" && s.engine === "MSSQL"],
  POSTGRESQL: ["PostgreSQL", (s) => s.type === "CLIENT_SERVER" && s.engine === "POSTGRESQL"],
  FILE: ["Файловые", (s) => s.type === "FILE"],
};

function basesToolbar(sources, ctx, fill) {
  const input = el("input", { type: "search", placeholder: "Поиск по имени или серверу", value: BaseFilters.q });
  input.addEventListener("input", () => { BaseFilters.q = input.value; fill(); });

  const chips = el("div", { className: "chips" });
  const drawChips = () => {
    const count = (fn) => sources.filter((s) => fn(s, ctx.states.get(s.native_id))).length;
    const chip = (label, on, onclick) => el("button", { type: "button", className: `chip${on ? " on" : ""}`, onclick }, label);
    const kinds = Object.entries(BASE_KIND_FILTERS).filter(([, [, fn]]) => count(fn) > 0);
    chips.replaceChildren(
      ...Object.entries(BASE_STATE_FILTERS).map(([key, [label, fn]]) =>
        chip(`${label} · ${count(fn)}`, BaseFilters.state === key, () => { BaseFilters.state = key; drawChips(); fill(); })),
      kinds.length > 1 ? el("span", { className: "chip-sep" }) : "",
      ...(kinds.length > 1 ? kinds : []).map(([key, [label, fn]]) =>
        chip(`${label} · ${count(fn)}`, BaseFilters.kind === key,
          () => { BaseFilters.kind = BaseFilters.kind === key ? "" : key; drawChips(); fill(); })),
    );
  };
  drawChips();

  return el("div", { className: "toolbar" },
    el("label", { className: "search" }, icon("search", 18, "muted"),
      el("span", { className: "sr-only" }, "Поиск по имени базы"), input),
    chips,
    el("span", { className: "sort-hint" }, "Сначала проблемные и давно без копии"),
  );
}

function basesResults(rows, ctx) {
  const q = BaseFilters.q.trim().toLowerCase();
  const [, stateFn] = BASE_STATE_FILTERS[BaseFilters.state];
  const kindFn = BASE_KIND_FILTERS[BaseFilters.kind]?.[1] || (() => true);
  const shown = rows.filter((s) => stateFn(s, ctx.states.get(s.native_id)) && kindFn(s)
    && (!q || s.name.toLowerCase().includes(q) || (s.coordinate || "").toLowerCase().includes(q)));

  if (!shown.length) {
    return [emptyState("Ничего не нашлось", "Под этот поиск и фильтры баз нет.", "search")];
  }
  return [
    el("div", { className: "list phone-only" }, ...shown.map((s) => baseRow(s, ctx))),
    el("div", { className: "table-wrap desk-only" }, basesTable(shown, ctx)),
    el("div", { className: "list-foot" }, `Показано ${shown.length} из ${rows.length}`),
  ];
}

// copyWords — когда была копия и когда следующая, коротко.
function lastCopyWords(s) {
  if (!s.last_success_at) return s.policy_id ? "копий ещё не было" : "";
  const d = new Date(s.last_success_at);
  return dayDiff(d) === 0 ? `копия ${hhmm(d)}` : `копия ${fmtAgo(s.last_success_at)}`;
}

function baseRow(s, ctx) {
  const st = ctx.states.get(s.native_id);
  const policy = ctx.policyOf(s);
  const pr = s.last_task?.progress;
  const parts = [kindTitle(s)];
  if (s.status === "DISCOVERED") parts.push("найдена, ещё проверяется");
  else if (!policy) parts.push("без политики");
  else {
    parts.push(policy.name);
    if (st.running) parts.push(`идёт копия${pr?.percent != null ? `, ${pr.percent}%` : ""}`);
    else {
      const last = lastCopyWords(s);
      if (last) parts.push(last);
      if (st.tone === "ok" && s.next_run_at && new Date(s.next_run_at) > new Date()) parts.push(`след. ${hhmm(new Date(s.next_run_at))}`);
    }
  }
  const word = st.running ? "Идёт" : shortWord(st);
  return el("a", { className: "item base-row", href: routeHash("base", s.native_id) },
    dot(st.running ? "warn" : st.tone, true),
    el("span", { className: "grow" },
      el("span", { className: "item-title" }, s.name),
      el("span", { className: "item-sub" }, parts.join(" · "))),
    pill(word, st.running ? "neutral" : st.tone),
  );
}

// shortWord — статус для узкой пилюли на телефоне.
function shortWord(st) {
  if (st.word.endsWith("без копии")) return "Давно";
  return st.word;
}

function basesTable(rows, ctx) {
  const th = (text, cls = "") => el("th", { className: cls }, text);
  return el("table", { className: "table" },
    el("thead", {}, el("tr", {},
      th("База"), th("Статус"), th("Тип · где"), th("Политика"), th("Последняя копия"), th("Следующая"), th("", "act"))),
    el("tbody", {}, ...rows.map((s) => {
      const st = ctx.states.get(s.native_id);
      const policy = ctx.policyOf(s);
      const pr = s.last_task?.progress;
      const place = placeOf(s);
      const lastFailed = s.last_task?.status === "FAILED";
      // Конфигурация файловой базы (v1.37): «Колос» оператору мало что
      // говорит, «Бухгалтерия предприятия 3.0.145» — говорит всё.
      const cfg = s.configuration?.name
        ? s.configuration.name + (s.configuration.version ? " " + s.configuration.version : "")
        : "";
      // Незавершённое обновление конфигурации (#34): копия снимется, но
      // восстановится промежуточное состояние — оператор должен знать это до,
      // а не после восстановления.
      const cfgNote = s.configuration?.update_incomplete ? " (обновление не завершено)" : "";
      return rowLink(el("tr", { className: st.tone === "danger" ? "row-danger" : "" },
        el("td", { className: "cell-wrap" }, el("a", { className: "cell-name", href: routeHash("base", s.native_id) }, s.name),
          s.data_category === "PDN" ? el("span", { className: "tag-pdn" }, "ПДн") : "",
          cfg ? el("span", { className: "muted", title: "Конфигурация в базе" }, " · ", cfg) : "",
          cfgNote ? el("span", { className: "tag-pdn", title: "В базе незавершённое обновление конфигурации" }, cfgNote) : ""),
        el("td", {}, st.running
          ? statusText(`Идёт копия${pr?.percent != null ? ` · ${pr.percent}%` : ""}`, "warn")
          : statusText(st.word, st.tone)),
        el("td", { className: "cell-place", title: s.coordinate }, kindTitle(s), " · ",
          el("span", { className: "muted" }, place.short)),
        el("td", { className: policy ? "" : "muted" }, policy ? policy.name : "без защиты"),
        el("td", {}, s.last_success_at ? fmtShort(s.last_success_at) : el("span", { className: "muted" }, "—"),
          lastVerified(s, ctx) ? el("span", { className: "muted" }, " · проверена") : "",
          lastFailed && !st.running ? el("span", { className: "danger-text" }, " · последняя упала") : ""),
        el("td", {}, nextWords(s, st)),
        el("td", { className: "act" }, baseAction(s, st, ctx.newest.get(s.native_id), "sm") || ""),
      ), routeHash("base", s.native_id));
    })),
  );
}

// lastVerified — последняя копия базы уже проверена восстановлением.
function lastVerified(s, ctx) {
  const p = ctx.newest.get(s.native_id);
  return p && s.last_success_at && Math.abs(new Date(p.created_at) - new Date(s.last_success_at)) < 3600e3;
}

// nextWords — следующая копия: когда, «сейчас» или почему не будет.
function nextWords(s, st) {
  if (!s.policy_id) return el("span", { className: "muted" }, "—");
  if (st.tone === "danger") return el("span", { className: "warn-text" }, "не снимется");
  if (st.running) return el("span", { className: "muted" }, "сейчас");
  if (s.queued) return el("span", { className: "muted" }, "в очереди");
  if (!s.next_run_at) return el("span", { className: "muted" }, "—");
  return el("span", { className: "muted" }, new Date(s.next_run_at) <= new Date() ? "скоро" : fmtShort(s.next_run_at));
}

// baseAction — одно главное действие для базы в строке списка или карточке.
function baseAction(s, st, point, size = "") {
  if (!canOperate()) return null;
  // Пропавшую базу не чинят учёткой и не снимают: из неё только восстанавливаются.
  if (st.tone === "danger") {
    return point ? button("Восстановить", { kind: "primary", size, onclick: () => restoreDialog(point, s) }) : null;
  }
  if (needsCredentials(s) && (s.policy_id || s.status === "DEGRADED")) {
    return button("Задать учётку", { size, onclick: () => credentialsForm(s) });
  }
  if (s.status === "PARKED") {
    return button("К вопросу", { kind: "gov-soft", size, onclick: () => { window.scrollTo(0, 0); $(".qcard")?.focus(); } });
  }
  if (s.policy_id && s.status === "OK" && !st.running && !s.queued) {
    return button("Снять сейчас", { kind: "outline", size, onclick: () => backupNow(s) });
  }
  if (canProtect(s)) {
    return button("Взять под защиту", { kind: "outline", size, onclick: () => protectForm(s) });
  }
  return null;
}

// canProtect — копию под защиту берут только усыновлением (инв. 12), её
// кнопки нет: вопрос о ней задаёт карточка распознавания.
const canProtect = (s) => !s.policy_id && s.role !== "COPY" && !["PARKED", "IGNORED", "ABSORBED"].includes(s.status);

async function backupNow(s) {
  try {
    await api(`/sources/${s.native_id}/backup`, { method: "POST" });
    toast(`Копия ${s.name} поставлена в очередь`);
  } catch (e) {
    toast(e.message, true);
  }
  reroute({ soft: true });
}

// ── Вопрос о природе: один за раз (§13.1, §13.3) ─────────────────────────

function natureCard(item, count, sources = []) {
  const src = sources.find((s) => s.native_id === item.SourceID);
  const where = src ? placeOf(src).short : "";
  const card = el("section", { className: "qcard", tabIndex: -1 },
    el("div", { className: "q-body" },
      el("div", { className: "q-label" }, `Вопрос о природе · 1 из ${count}`),
      el("div", { className: "q-text" },
        el("b", {}, item.SourceName), where ? ` на ${where}` : "",
        " похожа на копию защищаемой ", el("b", {}, item.LineageName || "базы"),
        ": совпадает происхождение данных. Ответ запомнится.")),
  );
  if (canOperate()) {
    card.append(el("div", { className: "q-actions" },
      button("Это самостоятельная база", { kind: "primary", onclick: () => adoptForm(item) }),
      button("Оставить как есть", { kind: "gov-outline", onclick: () => answerNature(item, "KEEP_PARKED"),
        title: "База останется отложенной копией без защиты; вопрос закроется" }),
      button("Это копия", { kind: "gov-outline", onclick: () => answerNature(item, "REJECT_IGNORE") }),
    ));
  }
  return card;
}

async function answerNature(item, decision) {
  try {
    await api(`/sources/${item.SourceID}/recognition`, { method: "POST", body: { decision } });
    toast("Ответ запомнен");
  } catch (e) {
    toast(e.message, true);
  }
  reroute({ soft: true });
}
