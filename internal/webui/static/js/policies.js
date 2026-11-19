"use strict";
// Политики и хранилища (макеты D-Policies, D-Storage, M-Policies, M-Storage):
// один раздел с переключателем. Слева — карточки, справа (на телефоне —
// вместо списка) — форма: новая версия политики с последствиями до
// сохранения, скорость хранилища с окнами и схемой недели, новое хранилище.
//
// Правим намерение (§13.1): версия политики forward-only, прежняя остаётся в
// истории, снятые точки доживают по своей схеме (мастер §10.4).

// Что открыто справа: { kind: "policy"|"versions"|"throttle"|"folder"|"s3", id }.
const PolicyUI = { panel: null };

async function renderPolicies(tab = "policies", { soft = false } = {}) {
  if (!soft) render(loading(tab === "storage" ? "Хранилища" : "Политики"));
  let d;
  try {
    const [policies, destinations, sources, selfbackup, points] = await Promise.all([
      api("/policies"), api("/destinations"), api("/sources"), api("/settings/selfbackup"), api("/catalog"),
    ]);
    d = { policies, destinations, sources, selfbackup, points };
  } catch (e) {
    return handleLoadError(e);
  }
  const active = d.policies.filter((p) => p.active);
  if (PolicyUI.panel && PolicyUI.panel.tab !== tab) PolicyUI.panel = null;

  // Переключатель — на телефоне: там оба раздела живут в «Ещё». На десктопе
  // у каждого свой пункт меню.
  const switcher = el("nav", { className: "segmented phone-only" },
    el("a", { href: "#/policies", ariaCurrent: tab === "policies" ? "page" : null }, `Политики · ${active.length}`),
    el("a", { href: "#/storage", ariaCurrent: tab === "storage" ? "page" : null }, `Хранилища · ${d.destinations.length}`));
  for (const a of switcher.children) if (!a.ariaCurrent) a.removeAttribute("aria-current");

  const actions = [];
  if (canOperate()) {
    if (tab === "policies") {
      actions.push(button("Новая политика", { kind: "primary", size: "md", onclick: () => openPanel({ tab, kind: "policy", id: null }) }));
    } else {
      actions.push(button("Добавить хранилище", { kind: "primary", size: "md", onclick: () => openPanel({ tab, kind: "new" }) }));
    }
  }

  const list = tab === "policies" ? policyCards(active, d) : storageCards(d);
  const panel = PolicyUI.panel ? policyPanel(PolicyUI.panel, d) : null;
  const view = el("div", { className: "screen policies" },
    el("header", { className: "screen-head" },
      el("h1", {}, tab === "storage" ? "Хранилища" : "Политики"), switcher,
      actions.length ? el("div", { className: "head-actions" }, ...actions) : ""),
    el("div", { className: `split${panel ? " with-panel" : ""}` },
      el("div", { className: "split-main" }, ...list),
      panel ? el("div", { className: "split-side" }, panel) : ""),
  );
  render(view, { soft });
  // Пока открыта форма — не обновляемся: перерисовка стёрла бы ввод.
  if (!PolicyUI.panel) scheduleRefresh(false);
}

function openPanel(p) {
  PolicyUI.panel = p;
  reroute();
  window.scrollTo(0, 0);
}
function closePanel() {
  PolicyUI.panel = null;
  reroute();
}

function policyPanel(p, d) {
  switch (p.kind) {
    case "policy": return policyEditor(d.policies.find((x) => x.id === p.id && x.active) || null, d);
    case "versions": return policyVersions(p.id, d);
    case "throttle": return throttleEditor(d.destinations.find((x) => x.id === p.id), d);
    case "new": return storageChooser();
    case "folder": return folderEditor();
    case "s3": return s3Editor();
    case "sftp": return sftpEditor();
    case "ftp": return ftpEditor();
    case "yadisk": return yadiskEditor();
    case "rename": return renameEditor(d.destinations.find((x) => x.id === p.id));
    case "access": return accessEditor(d.destinations.find((x) => x.id === p.id));
    case "quota": return quotaEditor(d.destinations.find((x) => x.id === p.id), d);
  }
  return null;
}

// ── Карточки политик ──────────────────────────────────────────────────────

function policyCards(active, d) {
  if (!active.length) {
    return [emptyState("Политик пока нет", "Политика — когда снимать копию, каким способом, сколько хранить и куда класть.", "policy")];
  }
  const destName = (id) => d.destinations.find((x) => x.id === id)?.name || id;
  return active.map((p) => {
    const g = gfsOf(p);
    const open = PolicyUI.panel && ["policy", "versions"].includes(PolicyUI.panel.kind) && PolicyUI.panel.id === p.id;
    return el("article", { className: `pcard${open ? " on" : ""}` },
      el("div", { className: "pcard-head" },
        el("span", { className: "pcard-title" }, p.name), pill(`версия ${p.version}`, "neutral")),
      brokenText(p.name) ? el("div", { className: "warn-note" }, "Имя испорчено кодировкой при создании — задайте его в новой версии.") : "",
      el("div", { className: "pcard-line" }, `${methodCard(p.method_class)} · ${humanCron(p.cron_schedule, p.timezone)}`),
      el("div", { className: "pcard-line" }, `${PRESET_NAMES[p.retention_preset] || p.retention_preset} ${g.daily ?? 0}-${g.weekly ?? 0}-${g.monthly ?? 0} · ${(p.destinations || []).map(destName).join(", ") || "хранилище не задано"}`),
      el("div", { className: "pcard-meta" }, [
        `${p.sources_count} ${plural(p.sources_count, ["база", "базы", "баз"])}`,
        `${p.alive_points_count} ${plural(p.alive_points_count, ["снятая точка", "снятые точки", "снятых точек"])}`,
        p.next_run_at ? `ближайшая — ${fmtShort(p.next_run_at)}` : "",
      ].filter(Boolean).join(" · ")),
      el("div", { className: "pcard-actions" },
        canOperate() ? button("Новая версия", { size: "md", onclick: () => openPanel({ tab: "policies", kind: "policy", id: p.id }) }) : "",
        p.version > 1 ? el("button", { type: "button", className: "link-btn", onclick: () => openPanel({ tab: "policies", kind: "versions", id: p.id }) },
          `История версий · ${p.version}`) : ""),
    );
  });
}

const methodCard = (c) => ({ SNAPSHOT: "Снимок диска", PHYSICAL: "Резервная копия MS SQL", LOGICAL: "Выгрузка PostgreSQL" }[c] || c);

// policyVersions — история: что действует, что и когда менялось, сколько
// точек ещё доживает по каждой версии (v1.15).
function policyVersions(id, d) {
  const versions = d.policies.filter((p) => p.id === id).sort((a, b) => b.version - a.version);
  const destName = (x) => d.destinations.find((y) => y.id === x)?.name || x;
  return el("section", { className: "side-panel" },
    panelTitle(`История версий · ${versions[0]?.name || ""}`, "Точки, снятые по прежней версии, доживают по её схеме хранения."),
    el("ol", { className: "versions" }, ...versions.map((p, i) => {
      const prev = versions[i + 1];
      const changed = prev ? policyChangeWords(prev, p, destName) : [];
      const pts = p.version_points_count ?? 0;
      return el("li", { className: p.active ? "on" : "" },
        el("span", { className: "v-title" }, `Версия ${p.version}${p.active ? " · действует" : ""}`),
        el("span", { className: "v-sub" }, [`создана ${fmtShort(p.created_at)}`,
          p.active ? "" : pts ? `${pts} ${plural(pts, ["точка ещё хранится", "точки ещё хранятся", "точек ещё хранится"])} по ней` : "точек по ней не осталось",
        ].filter(Boolean).join(" · ")),
        changed.length ? el("span", { className: "v-change" }, `изменено: ${changed.join(", ")}`) : "");
    })),
    el("div", { className: "side-actions" }, button("Закрыть", { onclick: closePanel })),
  );
}

// policyChangeWords — что поменялось между версиями, словами и с «было → стало».
function policyChangeWords(a, b, destName) {
  const out = [];
  const shown = (n) => (brokenText(n) ? "испорченное имя" : n);
  if (a.name !== b.name) out.push(`имя (${shown(a.name)} → ${shown(b.name)})`);
  if (a.cron_schedule !== b.cron_schedule || a.timezone !== b.timezone) {
    out.push(`расписание (${humanCron(a.cron_schedule, a.timezone)} → ${humanCron(b.cron_schedule, b.timezone)})`);
  }
  if (a.method_class !== b.method_class) out.push(`способ (${methodCard(a.method_class)} → ${methodCard(b.method_class)})`);
  if (retentionTitle(a) !== retentionTitle(b)) out.push(`хранение (${retentionTitle(a)} → ${retentionTitle(b)})`);
  if (JSON.stringify(a.destinations) !== JSON.stringify(b.destinations)) {
    out.push(`хранилище (${(a.destinations || []).map(destName).join(", ")} → ${(b.destinations || []).map(destName).join(", ")})`);
  }
  if (a.encryption_enabled !== b.encryption_enabled) out.push("шифрование");
  return out;
}

function panelTitle(title, sub) {
  return el("div", { className: "panel-titles" }, el("h2", {}, title), sub ? el("div", { className: "muted-2" }, sub) : "");
}

// ── Расписание словами ↔ cron ─────────────────────────────────────────────

const SCHEDULE_KINDS = {
  daily: "каждый день", weekdays: "по будням", hours: "каждые N часов", weekly: "раз в неделю", cron: "cron…",
};
const DOW_NAMES = ["воскресенье", "понедельник", "вторник", "среда", "четверг", "пятница", "суббота"];

// parseSchedule — cron из формы обратно в слова; чего не разобрали — cron.
function parseSchedule(cron) {
  const f = (cron || "").trim().split(/\s+/);
  const at = (h, m) => `${h.padStart(2, "0")}:${m.padStart(2, "0")}`;
  if (f.length === 5 && f[2] === "*" && f[3] === "*" && /^\d+$/.test(f[0])) {
    const [mi, h, , , dow] = f;
    if (/^\d+$/.test(h) && dow === "*") return { kind: "daily", time: at(h, mi) };
    if (/^\d+$/.test(h) && dow === "1-5") return { kind: "weekdays", time: at(h, mi) };
    if (/^\d+$/.test(h) && /^[0-7]$/.test(dow)) return { kind: "weekly", time: at(h, mi), dow: Number(dow) % 7 };
    const every = /^\*\/(\d+)$/.exec(h);
    if (every && dow === "*") return { kind: "hours", every: Number(every[1]), minute: Number(mi) };
  }
  return { kind: "cron", cron };
}

function buildCron(s) {
  const [h, m] = (s.time || "03:00").split(":").map((x) => String(Number(x)));
  switch (s.kind) {
    case "daily": return `${m} ${h} * * *`;
    case "weekdays": return `${m} ${h} * * 1-5`;
    case "weekly": return `${m} ${h} * * ${s.dow ?? 1}`;
    case "hours": return `${s.minute ?? 0} */${s.every || 6} * * *`;
  }
  return (s.cron || "").trim();
}

// nextRun — ближайший запуск по cron в часовом поясе, на стороне браузера:
// перебор часов на 8 суток вперёд, стенные часы пояса — через Intl. Нужен
// только для подсказки «ближайшая копия — …» до сохранения.
function nextRun(cron, tz) {
  const f = (cron || "").trim().split(/\s+/);
  if (f.length !== 5 || !/^\d+$/.test(f[0])) return null;
  const match = (field, v) => field.split(",").some((part) => {
    if (part === "*") return true;
    const step = /^\*\/(\d+)$/.exec(part);
    if (step) return v % Number(step[1]) === 0;
    const range = /^(\d+)-(\d+)$/.exec(part);
    if (range) return v >= Number(range[1]) && v <= Number(range[2]);
    return /^\d+$/.test(part) && Number(part) % (field === f[4] ? 7 : 1000) === v;
  });
  let fmt;
  try {
    fmt = new Intl.DateTimeFormat("en-US", { timeZone: tz || "UTC", hourCycle: "h23", weekday: "short", hour: "2-digit", minute: "2-digit", day: "2-digit" });
  } catch { return null; }
  const DOW = { Sun: 0, Mon: 1, Tue: 2, Wed: 3, Thu: 4, Fri: 5, Sat: 6 };
  const now = Date.now();
  const start = Math.floor(now / 3600e3) * 3600e3;
  for (let i = 0; i < 200; i++) {
    const t = start + i * 3600e3;
    const parts = Object.fromEntries(fmt.formatToParts(new Date(t)).map((x) => [x.type, x.value]));
    const hour = Number(parts.hour), dow = DOW[parts.weekday];
    if (!match(f[1], hour) || !match(f[4], dow) || !match(f[2], Number(parts.day))) continue;
    const at = t + (Number(f[0]) - Number(parts.minute)) * 60e3;
    if (at > now) return new Date(at);
  }
  return null;
}

// Пояса списком (README дизайна): российские и тот, что у браузера.
function zoneOptions(current) {
  const zones = ["Europe/Kaliningrad", "Europe/Moscow", "Europe/Samara", "Asia/Yekaterinburg", "Asia/Omsk",
    "Asia/Novosibirsk", "Asia/Krasnoyarsk", "Asia/Irkutsk", "Asia/Yakutsk", "Asia/Vladivostok", "Asia/Magadan",
    "Asia/Kamchatka", "UTC"];
  const local = Intl.DateTimeFormat().resolvedOptions().timeZone;
  for (const z of [local, current]) if (z && !zones.includes(z)) zones.push(z);
  const label = (z) => {
    let off = "";
    try {
      off = new Intl.DateTimeFormat("ru-RU", { timeZone: z, timeZoneName: "shortOffset" })
        .formatToParts(new Date()).find((x) => x.type === "timeZoneName")?.value || "";
    } catch { /* старый браузер — без смещения */ }
    const word = TZ_WORDS[z]?.replace(/^по /, "") || z;
    return `${word[0].toUpperCase()}${word.slice(1)}${off ? `, ${off.replace("GMT", "UTC")}` : ""}`;
  };
  return zones.map((z) => el("option", { value: z, selected: z === current }, label(z)));
}

// ── Форма политики ────────────────────────────────────────────────────────

function radioCard(name, value, checked, title, sub, onchange) {
  const input = el("input", { type: "radio", name, value, checked });
  input.addEventListener("change", onchange);
  return el("label", { className: "rcard" }, input,
    el("span", { className: "rcard-body" }, el("span", { className: "rcard-title" }, title), sub ? el("span", { className: "rcard-sub" }, sub) : ""));
}

function policyEditor(current, d) {
  const name = el("input", { type: "text", value: current?.name || "Классика" });
  let sched = parseSchedule(current?.cron_schedule || "0 3 * * *");
  const tz = el("select", {}, ...zoneOptions(current?.timezone || Intl.DateTimeFormat().resolvedOptions().timeZone || "Europe/Moscow"));
  const time = el("input", { type: "time", value: sched.time || "03:00" });
  const every = el("select", {}, ...[1, 2, 3, 4, 6, 8, 12].map((n) => el("option", { value: n, selected: n === (sched.every || 6) }, `каждые ${n} ч`)));
  const dow = el("select", {}, ...[1, 2, 3, 4, 5, 6, 0].map((n) => el("option", { value: n, selected: n === (sched.dow ?? 1) }, DOW_NAMES[n])));
  const cron = el("input", { type: "text", value: sched.kind === "cron" ? sched.cron : buildCron(sched), placeholder: "0 3 * * *" });
  const nextLine = el("div", { className: "hint" });

  const kindChips = el("div", { className: "chips wrap" });
  const schedFields = el("div", { className: "sched-fields" });
  const syncSched = () => {
    kindChips.replaceChildren(...Object.entries(SCHEDULE_KINDS).map(([k, label]) =>
      el("button", { type: "button", className: `chip${sched.kind === k ? " on" : ""}`, onclick: () => { sched.kind = k; syncSched(); } }, label)));
    const parts = [];
    if (["daily", "weekdays", "weekly"].includes(sched.kind)) parts.push(labeledInline("в", time));
    if (sched.kind === "weekly") parts.unshift(labeledInline("день", dow));
    if (sched.kind === "hours") parts.push(every);
    if (sched.kind === "cron") parts.push(cron);
    parts.push(labeledInline("пояс", tz));
    schedFields.replaceChildren(...parts);
    const c = currentCron();
    const next = nextRun(c, tz.value);
    nextLine.textContent = next ? `Ближайшая копия по этому расписанию — ${fmtShort(next.toISOString())}.` : `Расписание: ${c || "не задано"}.`;
  };
  const currentCron = () => sched.kind === "cron" ? cron.value.trim()
    : buildCron({ kind: sched.kind, time: time.value, dow: Number(dow.value), every: Number(every.value), minute: 0 });
  for (const x of [time, every, dow, cron, tz]) x.addEventListener("change", syncSched);
  cron.addEventListener("input", syncSched);

  // Способ: подходящий базам политики. Несовместимую пару сервер отвергнет с
  // именами баз (§8.5), но сказать заранее честнее.
  let method = current?.method_class || "SNAPSHOT";
  const under = current ? d.sources.filter((s) => s.policy_id === current.id) : [];
  const methodWarn = el("div", { className: "warn-note", hidden: true });
  const syncMethod = () => {
    const fit = { SNAPSHOT: (s) => s.type === "FILE", PHYSICAL: (s) => s.engine === "MSSQL" && s.type !== "FILE", LOGICAL: (s) => s.engine === "POSTGRESQL" && s.type !== "FILE" }[method];
    const misfit = under.filter((s) => !fit(s));
    methodWarn.hidden = !misfit.length;
    methodWarn.textContent = misfit.length
      ? `Под этой политикой ${misfit.length} ${plural(misfit.length, ["база", "базы", "баз"])}, которым способ «${methodCard(method)}» не подойдёт: ${misfit.slice(0, 3).map((s) => s.name).join(", ")}${misfit.length > 3 ? "…" : ""}. Сервер откажет.`
      : "";
  };
  const methods = el("div", { className: "rcards three" },
    radioCard("method", "SNAPSHOT", method === "SNAPSHOT", "Снимок диска", "файловые базы", () => { method = "SNAPSHOT"; syncMethod(); }),
    radioCard("method", "PHYSICAL", method === "PHYSICAL", "Копия MS SQL", "средствами SQL Server", () => { method = "PHYSICAL"; syncMethod(); }),
    radioCard("method", "LOGICAL", method === "LOGICAL", "Выгрузка PostgreSQL", "pg_dump", () => { method = "LOGICAL"; syncMethod(); }));

  // Хранение: пресеты и своя схема, с глубиной словами.
  let preset = current?.retention_preset || "GFS_CLASSIC";
  const g0 = current?.retention_preset === "CUSTOM" ? current.retention_gfs : GFS_PRESETS.GFS_CLASSIC;
  const num = (v) => el("input", { type: "number", min: "0", value: String(v ?? 0), className: "num-input" });
  const daily = num(g0.daily), weekly = num(g0.weekly), monthly = num(g0.monthly);
  const custom = el("div", { className: "gfs-custom" },
    labeledInline("дневных", daily), labeledInline("недельных", weekly), labeledInline("месячных", monthly));
  const depth = el("div", { className: "hint" });
  const gfs = () => preset === "CUSTOM"
    ? { daily: Number(daily.value), weekly: Number(weekly.value), monthly: Number(monthly.value) } : GFS_PRESETS[preset];
  const syncGFS = () => {
    custom.hidden = preset !== "CUSTOM";
    depth.textContent = depthWords(gfs());
  };
  for (const x of [daily, weekly, monthly]) x.addEventListener("input", syncGFS);
  const pick = (k) => () => { preset = k; syncGFS(); };
  const presets = el("div", { className: "rcards four" },
    radioCard("gfs", "SIMPLE", preset === "SIMPLE", "Простая", "7 дневных · неделя назад", pick("SIMPLE")),
    radioCard("gfs", "GFS_CLASSIC", preset === "GFS_CLASSIC", "Классика", "7-4-12 · год назад", pick("GFS_CLASSIC")),
    radioCard("gfs", "LONG", preset === "LONG", "Долгая", "14-8-24 · два года назад", pick("LONG")),
    radioCard("gfs", "CUSTOM", preset === "CUSTOM", "Своя", "дневных · недельных · месячных", pick("CUSTOM")));

  // Хранилище — одно, с местом рядом. Новой политике по умолчанию —
  // первое доступное: хранилище без доступа не должно выбираться молча.
  const reachable = d.destinations.find((x) => !x.space?.error) || d.destinations[0];
  let dest = current?.destinations?.[0] || reachable?.id || "";
  const dests = d.destinations.length
    ? el("div", { className: "rcards" }, ...d.destinations.map((x) =>
        radioCard("dest", x.id, x.id === dest, `${storageKind(x.plugin_type)} · ${x.name}`, spaceLine(x).text, () => { dest = x.id; })))
    : el("div", { className: "warn-note" }, "Хранилищ нет — копиям некуда ложиться. Заведите хранилище в разделе «Хранилища».");

  // Предел параллельности. По умолчанию 1 — безопасно; больше имеет смысл
  // только когда базы лежат на разных экземплярах СУБД (v1.45).
  let parallel = current?.max_parallel || 1;
  const parallelHint = el("div", { className: "hint" });
  const syncParallel = () => {
    parallelHint.textContent = parallel === 1
      ? "Одна копия за раз — безопасный выбор: диск и VSS не делятся между задачами."
      : `До ${parallel} копий одновременно. Базы одного экземпляра СУБД всё равно пойдут по очереди.`;
  };
  const parallelCards = el("div", { className: "rcards four" }, ...[1, 2, 3, 4].map((n) =>
    radioCard("parallel", String(n), parallel === n, String(n), n === 1 ? "по одной" : "одновременно", () => { parallel = n; syncParallel(); })));

  const err = el("div", { className: "err" });
  const next = current ? current.version + 1 : 1;
  const consequences = current ? el("div", { className: "note" }, icon("info", 16, "muted"), el("span", {},
    "После сохранения ", el("b", {}, `${current.sources_count} ${plural(current.sources_count, ["база", "базы", "баз"])}`),
    ` ${plural(current.sources_count, ["перейдёт", "перейдут", "перейдут"])} на версию ${next}. `,
    current.alive_points_count
      ? ["Уже снятые ", el("b", {}, `${current.alive_points_count} ${plural(current.alive_points_count, ["точка", "точки", "точек"])}`),
        " останутся храниться по прежней схеме — новая действует только на будущие копии."]
      : "Снятых точек у политики пока нет.")) : "";

  const save = button(current ? `Создать версию ${next}` : "Создать политику", { kind: "primary", onclick: async () => {
    err.textContent = "";
    if (!dest) { err.textContent = "Сначала заведите хранилище — копиям некуда ложиться."; return; }
    const body = {
      name: name.value.trim(),
      cron_schedule: currentCron(),
      timezone: tz.value,
      method_class: method,
      retention_preset: preset,
      retention_gfs: gfs(),
      // Чего форма не показывает, переносится из текущей версии как было:
      // шифрование выключается только осознанно (§12.1), не правкой расписания.
      verification_rules: current?.verification_rules || { deep_verify_days: 7 },
      encryption_enabled: current ? current.encryption_enabled : true,
      naming_template: current?.naming_template || "{base}_{date}_{time}_{short}",
      // Предел параллельности: по умолчанию 1 (одна база за раз). Меняется
      // осознанно — конкуренция за диск SQL-сервера не ускоряет копии.
      max_parallel: parallel,
      destinations: [dest],
    };
    save.disabled = true;
    try {
      if (!current) {
        await api("/policies", { method: "POST", body });
        toast("Политика создана");
      } else {
        const res = await api(`/policies/${current.id}/versions`, { method: "POST", body });
        toast(`Действует версия ${res.version} · баз переведено: ${res.sources_moved}${res.warning ? ` · ${res.warning}` : ""}`);
      }
      closePanel();
    } catch (e) {
      err.textContent = e.message;
      save.disabled = false;
    }
  } });

  syncSched();
  syncMethod();
  syncGFS();
  syncParallel();
  return el("section", { className: "side-panel" },
    panelTitle(current ? `Новая версия «${current.name}»` : "Новая политика",
      current ? `Версия ${next} заменит версию ${current.version}. Прежняя останется в истории.` : "Когда снимать копию, каким способом, сколько хранить и куда класть."),
    field("Имя", name),
    field("Когда снимать копию", kindChips, schedFields, nextLine),
    field("Способ", methods, methodWarn),
    field("Сколько копий хранить", presets, custom, depth),
    field("Куда класть копии", dests),
    field("Сколько копий одновременно", parallelCards, parallelHint),
    consequences,
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// depthWords — на какую глубину даёт откатиться схема хранения.
function depthWords(g) {
  const parts = [];
  if (g.daily) parts.push(`любой из последних ${g.daily} ${plural(g.daily, ["дня", "дней", "дней"])}`);
  if (g.weekly) parts.push(`любую из ${g.weekly} ${plural(g.weekly, ["недели", "недель", "недель"])}`);
  if (g.monthly) parts.push(`любой из ${g.monthly} ${plural(g.monthly, ["месяца", "месяцев", "месяцев"])}`);
  const total = (g.daily || 0) + (g.weekly || 0) + (g.monthly || 0);
  if (!total) return "Копии не будут храниться — так нельзя.";
  return `До ${total} ${plural(total, ["точки", "точек", "точек"])}: можно откатиться на ${parts.join(", ")}.`;
}

function field(label, ...kids) {
  return el("div", { className: "form-field" }, el("div", { className: "form-label" }, label), ...kids);
}
function labeledInline(text, input) {
  return el("label", { className: "inline-field" }, el("span", {}, text), input);
}

// ── Хранилища ─────────────────────────────────────────────────────────────

function storageCards(d) {
  if (!d.destinations.length) {
    return [emptyState("Хранилищ нет", "Копиям некуда ложиться: заведите папку на другом диске или бакет S3.", "folder")];
  }
  const sbDest = d.selfbackup?.destination_id;
  return d.destinations.map((x) => {
    const sp = x.space;
    const state = !sp ? ["не проверялось", "neutral"] : sp.error ? ["нет доступа", "danger"] : ["доступно", "ok"];
    const where = storageWhere(x);
    const diskLike = (x.plugin_type === "local" || x.plugin_type === "sftp") && !x.endpoint?.quota_bytes;
    const writers = d.policies.filter((p) => p.active && (p.destinations || []).includes(x.id)).map((p) => p.name);
    if (sbDest === x.id) writers.push("самобэкап");
    const pts = d.points.filter((p) => p.destination_id === x.id && p.artifact_state === "ALIVE").length;

    const usage = (() => {
      if (!sp) return el("div", { className: "muted-2" }, "Место ещё не замерено — нажмите «Проверить доступ».");
      if (sp.error) return el("div", { className: "danger-text small" }, sp.error);
      if (sp.unlimited) return el("div", { className: "muted-2" }, "Квота не задана — место для Архикона не меряется.");
      const used = sp.total_bytes - sp.free_bytes;
      const line = spaceLine(x);
      return el("div", { className: "usage" },
        el("div", { className: "usage-line" },
          el("span", {}, diskLike ? "Занято на диске" : "Занято"),
          el("span", {}, diskLike
            ? `${fmtBytes(used)} · свободно ${fmtBytes(sp.free_bytes)} из ${fmtBytes(sp.total_bytes)}`
            : `${fmtBytes(used)} из ${fmtBytes(sp.total_bytes)} квоты`)),
        progressBar(line.pct, line.tone));
    })();

    // Блокировка: показываем ФАКТ, а не намерение. Оператор должен видеть, что
    // бакет действительно не даст удалить копию, — иначе «immutable» остаётся
    // словом в описании назначения.
    const imm = x.immutability;
    const lockLine = imm
      ? el("div", { className: `pcard-line${imm.required && !imm.supported ? " danger-text" : ""}` },
          "Блокировка копий: ",
          el("b", {}, imm.supported
            ? `включена${imm.mode ? ` · ${imm.mode}` : ""}${imm.days ? ` · ${imm.days} дн.` : ""}`
            : "нет"),
          imm.reason ? el("span", { className: "muted-2" }, ` — ${imm.reason}`) : "",
          imm.required && !imm.supported ? el("span", {}, " · в описании задана, а бакет её не даёт") : "")
      : "";

    const result = el("div", { className: "check-result flush", hidden: true });
    const checkBtn = button("Проверить доступ", { size: "md", onclick: async () => {
      checkBtn.disabled = true;
      result.hidden = false;
      result.className = "check-result flush";
      result.textContent = "проверяю…";
      try {
        const r = await api(`/destinations/${x.id}/check`, { method: "POST" });
        result.className = `check-result flush ${r.ok ? "ok" : "danger"}`;
        result.replaceChildren(icon(r.ok ? "check" : "error", 16), r.ok ? "доступ есть, место замерено" : r.space?.error || "нет доступа");
        setTimeout(() => reroute({ soft: true }), 1200);
      } catch (e) {
        result.className = "check-result flush danger";
        result.textContent = e.message;
      }
      checkBtn.disabled = false;
    } });

    const open = ["throttle", "rename", "access", "quota"].includes(PolicyUI.panel?.kind) && PolicyUI.panel.id === x.id;
    return el("article", { className: `pcard${open ? " on" : ""}` },
      el("div", { className: "pcard-head" },
        icon(storageIcon(x.plugin_type), 18, "muted"),
        el("span", { className: "pcard-title" }, x.name), statusText(state[0], state[1])),
      brokenText(x.name) ? el("div", { className: "warn-note" }, "Имя испорчено кодировкой при создании — переименуйте хранилище.") : "",
      el("div", { className: "pcard-line mono-ish" }, where),
      usage,
      lockLine,
      el("div", { className: "pcard-line" }, "Скорость сейчас: ", el("b", {}, fmtLimit(x.throttle_now_bps)),
        x.throttle_schedule?.windows?.length ? ` · окон расписания: ${x.throttle_schedule.windows.length}` : "",
        ` · обычно ${fmtLimit(x.throttle_bps)}`),
      el("div", { className: "pcard-meta" }, writers.length
        ? `Сюда ${writers.length > 1 ? "пишут" : "пишет"}: ${writers.join(", ")} · ${pts} ${plural(pts, ["точка", "точки", "точек"])}`
        : "Сюда пока никто не пишет"),
      result,
      el("div", { className: "pcard-actions" }, checkBtn,
        canOperate() ? button("Скорость", { size: "md", onclick: () => openPanel({ tab: "storage", kind: "throttle", id: x.id }) }) : "",
        canOperate() ? button("Квота", { size: "md", onclick: () => openPanel({ tab: "storage", kind: "quota", id: x.id }) }) : "",
        canOperate() ? button("Переименовать", { kind: "outline", size: "md", onclick: () => openPanel({ tab: "storage", kind: "rename", id: x.id }) }) : "",
        canOperate() && x.plugin_type !== "local" ? button("Сменить доступ", { kind: "outline", size: "md", onclick: () => openPanel({ tab: "storage", kind: "access", id: x.id }) }) : "",
        // Удалить можно только неиспользованное (v1.23); сервер проверит
        // и истёкшие копии, которых карточка не видит, — и скажет причину.
        canOperate() && !writers.length ? button("Удалить", { kind: "ghost-plain", size: "md", onclick: () => deleteDestination(x, result) }) : ""),
    );
  });
}

// deleteDestination — удалить хранилище, заведённое с ошибкой (v1.23).
async function deleteDestination(x, result) {
  const ok = await confirmDialog({
    title: `Удалить «${x.name}»?`,
    text: "Удаляется только хранилище, на которое Архикон ничего не писал. Сами файлы на сервере не трогаются, пароль и ключи стираются.",
    ok: "Удалить", danger: true,
  });
  if (!ok) return;
  try {
    await api(`/destinations/${x.id}`, { method: "DELETE" });
    toast("Хранилище удалено");
    reroute({ soft: true });
  } catch (e) {
    result.hidden = false;
    result.className = "check-result flush danger";
    result.replaceChildren(icon("error", 16), e.message);
  }
}

// accessEditor — сменить доступ к хранилищу (v1.23): пароль, ключ, токен,
// ключи S3; у SFTP — ещё отпечаток ключа сервера. Адрес и путь не меняются:
// копии привязаны к хранилищу, переезд — новое хранилище.
function accessEditor(x) {
  if (!x) return null;
  const pw = (placeholder = "") => el("input", { type: "password", autocomplete: "new-password", placeholder });
  const text = (placeholder = "", className = "") => el("input", { type: "text", autocomplete: "off", placeholder, className });
  const ep = x.endpoint || {};
  let fields = [], creds = () => null, hostKey = null;
  switch (x.plugin_type) {
    case "sftp": {
      const user = text(), password = pw("пусто — входить ключом"), passphrase = pw("если ключ под фразой");
      const key = el("textarea", { placeholder: "-----BEGIN OPENSSH PRIVATE KEY-----", rows: 4, className: "mono-input" });
      hostKey = text(ep.host_key || "SHA256:…", "mono-input");
      // Сервер сменил ключ — его отпечаток уже в ошибке проверки доступа.
      const seen = (x.space?.error || "").match(/SHA256:[A-Za-z0-9+/]{43}/g)?.find((k) => k !== ep.host_key);
      fields = [field("Пользователь", user), field("Пароль", password), field("Закрытый ключ", key, passphrase),
        field("Новый отпечаток ключа сервера", hostKey, el("div", { className: "hint" },
          seen ? `Сервер сейчас показывает ${seen}. Сверьте с администратором сервера, прежде чем вписывать: чужой ключ — признак подмены.`
               : "Только если сервер сменил ключ. Пусто — прежний остаётся."))];
      creds = () => {
        if (!user.value.trim() && !password.value && !key.value.trim()) return null;
        if (!user.value.trim()) throw new Error("Укажите пользователя.");
        if (!password.value && !key.value.trim()) throw new Error("Нужен пароль или закрытый ключ.");
        const c = { user: user.value.trim() };
        if (password.value) c.password = password.value;
        if (key.value.trim()) c.private_key = key.value.trim();
        if (passphrase.value) c.passphrase = passphrase.value;
        return c;
      };
      break;
    }
    case "ftp": {
      const user = text(), password = pw();
      fields = [el("div", { className: "two" }, field("Пользователь", user), field("Пароль", password))];
      creds = () => {
        if (!user.value.trim() && !password.value) return null;
        if (!user.value.trim()) throw new Error("Укажите пользователя.");
        return { user: user.value.trim(), password: password.value };
      };
      break;
    }
    case "yandex_disk": {
      const token = pw("OAuth-токен");
      fields = [field("OAuth-токен", token)];
      creds = () => (token.value.trim() ? { token: token.value.trim() } : null);
      break;
    }
    case "s3": {
      const keyId = text(), secret = pw();
      fields = [field("Access key ID", keyId), field("Secret access key", secret)];
      creds = () => {
        if (!keyId.value.trim() && !secret.value) return null;
        if (!keyId.value.trim() || !secret.value) throw new Error("Нужны оба ключа.");
        return { access_key_id: keyId.value.trim(), secret_access_key: secret.value };
      };
      break;
    }
  }

  const err = el("div", { className: "err" });
  const save = button("Проверить и сохранить", { kind: "primary", onclick: async () => {
    err.textContent = "";
    const body = {};
    try {
      const c = creds();
      if (c) body.credentials = c;
    } catch (e) { err.textContent = e.message; return; }
    if (hostKey?.value.trim()) body.host_key = hostKey.value.trim();
    if (!body.credentials && !body.host_key) { err.textContent = "Заполните то, что меняется."; return; }
    if (save.dataset.force) body.force = true;
    save.disabled = true;
    try {
      const res = await api(`/destinations/${x.id}/access`, { method: "PUT", body });
      if (!res.saved) {
        err.textContent = `Нет доступа с новыми данными: ${res.space?.error || "причина неизвестна"}. Ничего не сохранено. Исправьте — или сохраните всё равно, если сервер сейчас просто недоступен.`;
        const label = save.textContent;
        save.dataset.force = "1";
        save.textContent = "Сохранить всё равно";
        save.closest("section")?.addEventListener("input", () => { delete save.dataset.force; save.textContent = label; }, { once: true });
        save.disabled = false;
        return;
      }
      toast(res.ok ? "Доступ сменён, доступ есть" : "Доступ сохранён, но проверка не прошла");
      closePanel();
    } catch (e) { err.textContent = e.message; save.disabled = false; }
  } });
  return el("section", { className: "side-panel" },
    panelTitle(`Сменить доступ · ${x.name}`, "Новые данные сначала проверяются. Прежние обратно не показываются; пустые поля — без изменений. Адрес и каталог не меняются: копии привязаны к хранилищу, для переезда заведите новое."),
    el("div", { className: "pcard-line mono-ish" }, storageWhere(x)),
    ...fields,
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// throttleEditor — скорость хранилища (v1.6): обычное ограничение и окна.
// Окно: дни, время с/по («ЧЧ:ММ», конец может быть 24:00, с > по — через
// полночь), лимит в Мбит/с (пусто — в это время без ограничения).
// Срабатывает первое подходящее окно; вне окон — обычное ограничение.
function throttleEditor(x) {
  if (!x) return null;
  const base = throttleInput(x.throttle_bps);
  const tz = el("select", {}, ...zoneOptions(x.throttle_schedule?.timezone || Intl.DateTimeFormat().resolvedOptions().timeZone || "Europe/Moscow"));
  const rows = el("div", { className: "windows" });
  const week = el("div", { className: "week" });
  const err = el("div", { className: "err" });

  const collect = () => [...rows.children].map((r) => r.collect());
  const drawWeek = () => {
    const ws = collect().filter(Boolean);
    const normal = mbpsToBps(base.value);
    week.replaceChildren(...DAY_NAMES.map((name, di) => el("div", { className: "week-row" },
      el("span", { className: "week-day" }, name),
      el("div", { className: "week-bar" }, ...Array.from({ length: 48 }, (_, slot) => {
        const minute = slot * 30;
        const w = ws.find((w) => windowCovers(w, di + 1, minute));
        const tone = w ? (w.bps ? "limit" : "free") : normal ? "limit-soft" : "normal";
        return el("span", { className: `slot ${tone}` });
      })))),
      el("div", { className: "week-legend" },
        el("span", {}, el("i", { className: "slot limit" }), "ограничено окном"),
        el("span", {}, el("i", { className: "slot free" }), "окно без ограничения"),
        el("span", {}, el("i", { className: `slot ${normal ? "limit-soft" : "normal"}` }), normal ? `обычно: ${fmtLimit(normal)}` : "обычный режим, без ограничения"),
        el("span", { className: "muted" }, "0 · 6 · 12 · 18 · 24 ч")));
  };

  const addRow = (w = { days: [1, 2, 3, 4, 5], from: "09:00", to: "19:00", bps: 20_000_000 }) => {
    const days = DAY_NAMES.map((n, i) => {
      const b = el("button", { type: "button", className: `day${!w.days?.length || w.days.includes(i + 1) ? " on" : ""}` }, n);
      b.onclick = () => { b.classList.toggle("on"); drawWeek(); };
      b.dataset.day = String(i + 1);
      return b;
    });
    const from = el("input", { type: "time", value: w.from });
    const to = el("input", { type: "time", value: w.to === "24:00" ? "23:59" : w.to });
    const limit = throttleInput(w.bps);
    limit.placeholder = "без";
    const row = el("div", { className: "window" },
      el("div", { className: "days" }, ...days),
      el("div", { className: "window-times" }, labeledInline("с", from), labeledInline("по", to),
        labeledInline("Мбит/с", limit),
        el("button", { type: "button", className: "link-btn danger-text", onclick: () => { row.remove(); drawWeek(); } }, "Удалить")));
    for (const i of [from, to, limit]) i.addEventListener("input", drawWeek);
    row.collect = () => {
      const picked = days.filter((b) => b.classList.contains("on")).map((b) => Number(b.dataset.day));
      // Не отмечен ни один день — не «каждый день», а ошибка: окно никогда не
      // сработало бы, и оператор этого не заметил бы.
      if (!picked.length) return null;
      return { days: picked.length === 7 ? [] : picked, from: from.value, to: to.value === "23:59" ? "24:00" : to.value, bps: mbpsToBps(limit.value) };
    };
    rows.append(row);
    drawWeek();
  };
  for (const w of x.throttle_schedule?.windows || []) addRow(w);
  base.addEventListener("input", drawWeek);
  drawWeek();

  const save = button("Сохранить", { kind: "primary", onclick: async () => {
    err.textContent = "";
    const windows = collect();
    if (windows.includes(null)) { err.textContent = "В каждом окне отметьте хотя бы один день."; return; }
    const body = { throttle_bps: mbpsToBps(base.value) };
    if (windows.length) body.schedule = { timezone: tz.value, windows };
    save.disabled = true;
    try {
      await api(`/destinations/${x.id}/throttle`, { method: "PUT", body });
      toast("Скорость сохранена");
      closePanel();
    } catch (e) { err.textContent = e.message; save.disabled = false; }
  } });

  return el("section", { className: "side-panel" },
    panelTitle(`Скорость · ${x.name}`, "Действует на заливку копий, самобэкап и проверку. Восстановление идёт без ограничения."),
    field("Обычное ограничение", el("div", { className: "inline-row" }, base, el("span", { className: "muted" }, "Мбит/с")),
      el("div", { className: "hint" }, "Вне окон расписания. Пусто — без ограничения.")),
    field("Окна расписания", labeledInline("пояс", tz), rows,
      button("Добавить окно", { kind: "outline", size: "md", onclick: () => addRow() }),
      el("div", { className: "hint" }, "Окна проверяются сверху вниз, срабатывает первое. Время «с» больше «по» — окно через полночь.")),
    field("Как это выглядит за неделю", week),
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel }),
      el("span", { className: "hint" }, "Меняется посреди заливки, перезапуск не нужен")),
  );
}

// windowCovers — попадает ли минута дня в окно (с переходом через полночь).
function windowCovers(w, day, minute) {
  const toMin = (s) => { const [h, m] = (s || "0:0").split(":").map(Number); return h * 60 + (m || 0); };
  const from = toMin(w.from), to = toMin(w.to);
  const inDays = (d) => !w.days?.length || w.days.includes(d);
  if (from <= to) return inDays(day) && minute >= from && minute < to;
  // Через полночь: вечер своего дня и утро следующего.
  const prev = day === 1 ? 7 : day - 1;
  return (inDays(day) && minute >= from) || (inDays(prev) && minute < to);
}

function throttleInput(bps = 0) {
  return el("input", { type: "number", min: "0", step: "0.1", className: "num-input wide",
    placeholder: "пусто — без ограничения", value: bps ? String(bps / 1e6) : "" });
}
const mbpsToBps = (v) => (Number(v) > 0 ? Math.round(Number(v) * 1e6) : 0);
const fmtMbps = (bps) => `${+(bps / 1e6).toFixed(2)} Мбит/с`;
const fmtLimit = (bps) => (bps ? `до ${fmtMbps(bps)}` : "без ограничения");
const DAY_NAMES = ["Пн", "Вт", "Ср", "Чт", "Пт", "Сб", "Вс"];

// renameEditor — имя хранилища (v1.16): ярлык для людей, копии лежат по
// ключам и никуда не двигаются.
function renameEditor(x) {
  if (!x) return null;
  const name = el("input", { type: "text", value: brokenText(x.name) ? "" : x.name, maxLength: 100, autofocus: true });
  const err = el("div", { className: "err" });
  const save = button("Сохранить", { kind: "primary", onclick: async () => {
    err.textContent = "";
    if (!name.value.trim()) { err.textContent = "Введите имя."; return; }
    save.disabled = true;
    try {
      await api(`/destinations/${x.id}/name`, { method: "PUT", body: { name: name.value.trim() } });
      toast("Хранилище переименовано");
      closePanel();
    } catch (e) { err.textContent = e.message; save.disabled = false; }
  } });
  return el("section", { className: "side-panel" },
    panelTitle(`Переименовать хранилище`, "Имя — для людей: копии лежат по ключам и никуда не двигаются, политики продолжат писать сюда же."),
    brokenText(x.name) ? el("div", { className: "warn-note" }, "Прежнее имя испорчено кодировкой при создании: исходные буквы не сохранились.") : "",
    field("Имя", name),
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// quotaEditor — квота хранилища (v1.32, экран с 18.11.2026): меняется на месте,
// без пересоздания назначения (пересоздание потеряло бы каталог — инв. 1).
// Подсказка считает не «сколько влезет», а сколько нужно: полный набор всех баз
// умножить на число копий GFS, иначе квота кончится на третью ночь.
function quotaEditor(x, d) {
  if (!x) return null;
  const cur = x.endpoint?.quota_bytes || 0;
  const input = el("input", { type: "number", min: "0", step: "1", className: "num-input wide",
    placeholder: "0 — без квоты", value: cur ? String(+(cur / 1024 ** 3).toFixed(1)) : "", autofocus: true });
  const err = el("div", { className: "err" });
  const fullSet = (d?.points || []).reduce((sum, p) => sum + (p.artifact_state === "ALIVE" ? (p.size_bytes || 0) : 0), 0);
  const hint = cur
    ? `Сейчас: ${fmtBytes(cur)}. Занято ${x.space?.total_bytes ? `${fmtBytes(x.space.total_bytes - x.space.free_bytes)} из ${fmtBytes(x.space.total_bytes)}` : "— не замерено"}.`
    : "Квота не задана — место для Архикона не меряется, копии растут, пока не кончится диск.";
  const need = fullSet ? `Полный набор копий сейчас — ${fmtBytes(fullSet)}; при GFS 7/4/6 их помещается 14–15 на базу.` : "";
  const save = button("Сохранить", { kind: "primary", onclick: async () => {
    err.textContent = "";
    const gib = Number(input.value);
    if (!Number.isFinite(gib) || gib < 0) { err.textContent = "Квота — неотрицательное число гибибайт (0 — без квоты)."; return; }
    const bytes = gib > 0 ? Math.round(gib * 1024 ** 3) : 0;
    if (fullSet && bytes > 0 && bytes < fullSet) {
      const ok = await confirmDialog({
        title: "Квоты меньше полного набора",
        text: `Полный набор копий уже занимает ${fmtBytes(fullSet)}. С квотой ${fmtBytes(bytes)} pre-flight откажет по месту — копии не начнутся.`,
        ok: "Всё равно сохранить",
      });
      if (!ok) return;
    }
    save.disabled = true;
    try {
      await api(`/destinations/${x.id}/quota`, { method: "PUT", body: { quota_bytes: bytes } });
      toast("Квота сохранена");
      closePanel();
      reroute({ soft: true });
    } catch (e) { err.textContent = e.message; save.disabled = false; }
  } });
  return el("section", { className: "side-panel" },
    panelTitle(`Квота · ${x.name}`, "Меняется на месте: адрес, ключи и путь не трогаются, копии остаются на месте (v1.32)."),
    field("Квота, ГиБ", input, el("div", { className: "hint" }, hint)),
    need ? el("div", { className: "hint" }, need) : "",
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// ── Новое хранилище ───────────────────────────────────────────────────────

// createDestination — завести и сразу проверить доступ: замер места заодно
// показывает, что ключи и путь верные.
async function createDestination(body, err, btn) {
  btn.disabled = true;
  err.textContent = "";
  try {
    // Проба до создания (v1.21): ошибка в пароле или адресе всплывает здесь,
    // в форме, а не мёртвым хранилищем в списке. Сервер может быть просто
    // выключен — тогда оператор создаёт всё равно.
    if (!btn.dataset.force) {
      const probe = await api("/destinations/probe", { method: "POST",
        body: { plugin_type: body.plugin_type, endpoint: body.endpoint, credentials: body.credentials } });
      if (!probe.ok) {
        err.textContent = `Нет доступа: ${probe.space?.error || "причина неизвестна"}. Исправьте настройки — или создайте всё равно, если сервер сейчас просто недоступен.`;
        const label = btn.textContent;
        btn.dataset.force = "1";
        btn.textContent = "Создать всё равно";
        btn.closest("section")?.addEventListener("input", () => {
          delete btn.dataset.force;
          btn.textContent = label;
        }, { once: true });
        btn.disabled = false;
        return;
      }
      // Ключ SFTP-сервера — тот, которому поверила проба.
      if (probe.host_key && !body.endpoint.host_key) body.endpoint.host_key = probe.host_key;
    }
    const res = await api("/destinations", { method: "POST", body });
    let checked = null;
    try { checked = await api(`/destinations/${res.id}/check`, { method: "POST" }); } catch { /* проверим позже */ }
    toast(checked?.ok ? "Хранилище заведено, доступ есть" : "Хранилище заведено, но доступа нет — проверьте настройки");
    closePanel();
    // SFTP: ключ сервера запомнен при создании (v1.20) — отпечаток надо
    // сверить с администратором сервера, иначе доверие было слепым.
    if (res.host_key) {
      openDialog(el("div", { className: "dialog-body" },
        el("div", { className: "dialog-title" }, "Ключ SFTP-сервера запомнен"),
        el("div", { className: "dialog-text" }, "Сверьте отпечаток с администратором сервера. Если сервер подменят, Архикон откажется к нему подключаться."),
        el("code", { className: "token-value" }, res.host_key),
        el("div", { className: "dialog-actions" }, button("Понятно", { kind: "primary", onclick: () => document.querySelector(".overlay")?.remove() }))),
        { label: "Ключ SFTP-сервера" });
    }
  } catch (e) {
    err.textContent = e.message;
    btn.disabled = false;
  }
}

function folderEditor() {
  const name = el("input", { type: "text", value: "Локальная папка" });
  const path = el("input", { type: "text", placeholder: "E:\\ArchikonBackups" });
  const throttle = throttleInput();
  const err = el("div", { className: "err" });
  const save = button("Создать", { kind: "primary", onclick: () => {
    err.textContent = "";
    if (!path.value.trim()) { err.textContent = "Укажите путь."; return; }
    createDestination({ name: name.value.trim(), plugin_type: "local", endpoint: { path: path.value.trim() }, throttle_bps: mbpsToBps(throttle.value) }, err, save);
  } });
  return el("section", { className: "side-panel" },
    panelTitle("Новое хранилище: папка", "Путь — как его видит машина Архикона: диск или шара."),
    field("Имя", name), field("Путь", path),
    field("Ограничение скорости", el("div", { className: "inline-row" }, throttle, el("span", { className: "muted" }, "Мбит/с"))),
    el("div", { className: "warn-note" }, "Папка на том же диске, что и базы, от отказа диска не спасёт — лучше другой диск или шара."),
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// storageChooser — какое хранилище добавить (v1.20).
function storageChooser() {
  const choice = (kind, iconName, title, text) => el("button", { type: "button", className: "choice-card", onclick: () => openPanel({ tab: "storage", kind }) },
    el("span", { className: "gate-mark small" }, icon(iconName, 22)),
    el("span", { className: "choice-card-body" }, el("span", { className: "choice-card-title" }, title), el("span", { className: "choice-card-text" }, text)),
    icon("chevronRight", 18, "muted"));
  return el("section", { className: "side-panel" },
    panelTitle("Добавить хранилище", "Куда класть копии. Лучше — не на тот же диск и не на тот же сервер, что и базы."),
    el("div", { className: "choice-cards" },
      choice("folder", "folder", "Папка", "Другой диск этой машины или сетевая папка (шара)."),
      choice("s3", "cloud", "S3", "Бакет в S3: Яндекс Object Storage, MinIO, Garage, AWS."),
      choice("sftp", "cloud", "SFTP", "Каталог на сервере по SSH: логин и пароль или ключ."),
      choice("ftp", "cloud", "FTP", "Каталог на FTP-сервере, лучше с шифрованием (FTPS)."),
      choice("yadisk", "cloud", "Яндекс Диск", "Папка на Диске, доступ по OAuth-токену.")),
    el("div", { className: "side-actions" }, button("Отмена", { kind: "ghost-plain", onclick: closePanel })));
}

// optionalQuota — «Квота, ГБ»: если у хранилища есть свой предел, pre-flight
// считает место от него.
function quotaInput() {
  return el("input", { type: "number", min: "0", placeholder: "ГБ, если есть предел", className: "num-input wide" });
}
const quotaBytes = (input) => (Number(input.value) > 0 ? Math.round(Number(input.value) * 1024 ** 3) : 0);

// sftpEditor — каталог на SFTP-сервере (v1.20). Ключ сервера: пусто —
// Архикон запомнит его при создании и покажет отпечаток сверить.
function sftpEditor() {
  const name = el("input", { type: "text", value: "SFTP" });
  const host = el("input", { type: "text", placeholder: "backup.example.ru" });
  const port = el("input", { type: "number", min: "1", max: "65535", value: "22", className: "num-input" });
  const path = el("input", { type: "text", value: "/backups/archikon" });
  const user = el("input", { type: "text", autocomplete: "off" });
  const password = el("input", { type: "password", autocomplete: "new-password", placeholder: "пусто — входить ключом" });
  const key = el("textarea", { placeholder: "-----BEGIN OPENSSH PRIVATE KEY-----", rows: 4, className: "mono-input" });
  const passphrase = el("input", { type: "password", autocomplete: "new-password", placeholder: "если ключ под фразой" });
  const hostKey = el("input", { type: "text", placeholder: "SHA256:… — пусто: запомнить при создании", className: "mono-input" });
  const quota = quotaInput();
  const throttle = throttleInput();
  const err = el("div", { className: "err" });
  const save = button("Создать и проверить", { kind: "primary", onclick: () => {
    err.textContent = "";
    if (!host.value.trim() || !path.value.trim() || !user.value.trim()) { err.textContent = "Нужны сервер, каталог и пользователь."; return; }
    if (!password.value && !key.value.trim()) { err.textContent = "Нужен пароль или закрытый ключ."; return; }
    const endpoint = { host: host.value.trim(), port: Number(port.value) || 22, path: path.value.trim() };
    if (hostKey.value.trim()) endpoint.host_key = hostKey.value.trim();
    if (quotaBytes(quota)) endpoint.quota_bytes = quotaBytes(quota);
    const credentials = { user: user.value.trim() };
    if (password.value) credentials.password = password.value;
    if (key.value.trim()) credentials.private_key = key.value.trim();
    if (passphrase.value) credentials.passphrase = passphrase.value;
    createDestination({ name: name.value.trim(), plugin_type: "sftp", endpoint, credentials, throttle_bps: mbpsToBps(throttle.value) }, err, save);
  } });
  return el("section", { className: "side-panel" },
    panelTitle("Новое хранилище: SFTP", "Пароль и ключ уходят в секреты под мастер-ключ и обратно не показываются."),
    el("div", { className: "two" }, field("Имя", name), field("Сервер", host)),
    el("div", { className: "two" }, field("Порт", port), field("Каталог на сервере", path)),
    field("Пользователь", user),
    field("Пароль", password),
    field("Закрытый ключ (вместо пароля или вместе с ним)", key, passphrase),
    field("Отпечаток ключа сервера", hostKey,
      el("div", { className: "hint" }, "Пусто — Архикон запомнит ключ сервера при первом подключении и покажет отпечаток: сверьте его с администратором.")),
    el("div", { className: "two" }, field("Квота, ГБ", quota), field("Ограничение скорости", el("div", { className: "inline-row" }, throttle, el("span", { className: "muted" }, "Мбит/с")))),
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// ftpEditor — каталог на FTP-сервере (v1.20). Без TLS пароль идёт открытым
// текстом — говорим об этом до кнопки.
function ftpEditor() {
  const name = el("input", { type: "text", value: "FTP" });
  const host = el("input", { type: "text", placeholder: "ftp.example.ru" });
  const port = el("input", { type: "number", min: "1", max: "65535", placeholder: "21", className: "num-input" });
  const path = el("input", { type: "text", value: "/backups/archikon" });
  const tls = el("select", {},
    el("option", { value: "explicit" }, "FTPS — шифровать (AUTH TLS)"),
    el("option", { value: "implicit" }, "FTPS — шифрованное подключение (порт 990)"),
    el("option", { value: "" }, "Без шифрования"));
  const insecure = el("input", { type: "checkbox" });
  const user = el("input", { type: "text", autocomplete: "off" });
  const password = el("input", { type: "password", autocomplete: "new-password" });
  const quota = quotaInput();
  const throttle = throttleInput();
  const plainWarn = el("div", { className: "warn-note", hidden: true },
    "Без шифрования пароль FTP идёт по сети открытым текстом. Сами копии зашифрованы Архиконом, но пароль от сервера — нет.");
  tls.onchange = () => { plainWarn.hidden = tls.value !== ""; };
  const err = el("div", { className: "err" });
  const save = button("Создать и проверить", { kind: "primary", onclick: () => {
    err.textContent = "";
    if (!host.value.trim() || !path.value.trim() || !user.value.trim()) { err.textContent = "Нужны сервер, каталог и пользователь."; return; }
    const endpoint = { host: host.value.trim(), path: path.value.trim() };
    if (Number(port.value) > 0) endpoint.port = Number(port.value);
    if (tls.value) endpoint.tls = tls.value;
    if (tls.value && insecure.checked) endpoint.tls_insecure = true;
    if (quotaBytes(quota)) endpoint.quota_bytes = quotaBytes(quota);
    createDestination({
      name: name.value.trim(), plugin_type: "ftp", endpoint,
      credentials: { user: user.value.trim(), password: password.value }, throttle_bps: mbpsToBps(throttle.value),
    }, err, save);
  } });
  return el("section", { className: "side-panel" },
    panelTitle("Новое хранилище: FTP", "Пароль уходит в секреты под мастер-ключ и обратно не показывается."),
    el("div", { className: "two" }, field("Имя", name), field("Сервер", host)),
    el("div", { className: "two" }, field("Порт", port), field("Каталог на сервере", path)),
    field("Шифрование", tls, el("label", { className: "check" }, insecure, "принимать самоподписанный сертификат")),
    plainWarn,
    el("div", { className: "two" }, field("Пользователь", user), field("Пароль", password)),
    el("div", { className: "two" }, field("Квота, ГБ", quota), field("Ограничение скорости", el("div", { className: "inline-row" }, throttle, el("span", { className: "muted" }, "Мбит/с")))),
    el("div", { className: "hint" }, "FTP не сообщает свободное место: задайте квоту, если она есть, — иначе pre-flight по месту не откажет."),
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// yadiskEditor — папка на Яндекс Диске (v1.20), доступ по OAuth-токену.
function yadiskEditor() {
  const name = el("input", { type: "text", value: "Яндекс Диск" });
  const path = el("input", { type: "text", value: "disk:/Архикон" });
  const token = el("input", { type: "password", autocomplete: "new-password", placeholder: "OAuth-токен" });
  const quota = quotaInput();
  const throttle = throttleInput();
  const err = el("div", { className: "err" });
  const save = button("Создать и проверить", { kind: "primary", onclick: () => {
    err.textContent = "";
    if (!path.value.trim() || !token.value.trim()) { err.textContent = "Нужны папка и токен."; return; }
    const endpoint = { path: path.value.trim() };
    if (quotaBytes(quota)) endpoint.quota_bytes = quotaBytes(quota);
    createDestination({
      name: name.value.trim(), plugin_type: "yandex_disk", endpoint,
      credentials: { token: token.value.trim() }, throttle_bps: mbpsToBps(throttle.value),
    }, err, save);
  } });
  return el("section", { className: "side-panel" },
    panelTitle("Новое хранилище: Яндекс Диск", "Токен уходит в секреты под мастер-ключ и обратно не показывается."),
    field("Имя", name),
    field("Папка на Диске", path, el("div", { className: "hint" }, "disk:/… — папка на Диске; app:/… — папка приложения.")),
    field("OAuth-токен", token, el("div", { className: "hint" },
      "Лучше отдельный аккаунт и приложение на oauth.yandex.ru с доступом только к папке приложения (app:/…): утёкший токен не откроет остальной Диск. Доступ ко всему Диску (чтение и запись) — только если нужна папка disk:/…. Токен живёт около года. Для пробы подойдёт отладочный токен из «Полигона» REST API Диска — но он даёт доступ ко всему Диску.")),
    el("div", { className: "two" }, field("Квота, ГБ", quota), field("Ограничение скорости", el("div", { className: "inline-row" }, throttle, el("span", { className: "muted" }, "Мбит/с")))),
    el("div", { className: "hint" }, "Без квоты место считается по свободному месту на Диске."),
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}

// s3Editor — бакет S3 (AWS и совместимые: Garage, MinIO, Яндекс). Описание
// уходит в журнал намерений, ключи — в секреты под мастер-ключ.
function s3Editor() {
  const name = el("input", { type: "text", value: "S3" });
  const endpoint = el("input", { type: "text", placeholder: "https://s3.example.ru" });
  const bucket = el("input", { type: "text", placeholder: "backups" });
  const prefix = el("input", { type: "text", value: "archikon" });
  const region = el("input", { type: "text", placeholder: "пусто — спросить у хранилища" });
  const quota = el("input", { type: "number", min: "0", placeholder: "ГБ, если у бакета есть квота" });
  const keyId = el("input", { type: "text", autocomplete: "off" });
  const secret = el("input", { type: "password", autocomplete: "new-password" });
  const throttle = throttleInput();
  // Блокировка (v1.36): «удалить нельзя до срока» — единственное, что делает
  // приёмник защитой от шифровальщика. Проверяется при создании: бакет без
  // Object Lock не примет запись с retention, и это выяснится здесь, а не ночью.
  const lockMode = el("select", { className: "num-input wide" },
    el("option", { value: "" }, "без блокировки — копию можно удалить"),
    el("option", { value: "COMPLIANCE" }, "COMPLIANCE — не удалит даже админ"),
    el("option", { value: "GOVERNANCE" }, "GOVERNANCE — снимается с правом bypass"));
  const lockDays = el("input", { type: "number", min: "1", max: "3650", placeholder: "дней, например 60", className: "num-input" });
  const err = el("div", { className: "err" });
  const save = button("Создать и проверить", { kind: "primary", onclick: () => {
    err.textContent = "";
    if (!endpoint.value.trim() || !bucket.value.trim() || !keyId.value.trim() || !secret.value) {
      err.textContent = "Нужны адрес, бакет и ключ доступа."; return;
    }
    if (lockMode.value && !(Number(lockDays.value) > 0)) {
      err.textContent = "Для блокировки нужен срок в днях: бессрочная блокировка ничего не защищает."; return;
    }
    const ep = { endpoint: endpoint.value.trim(), bucket: bucket.value.trim() };
    if (prefix.value.trim()) ep.prefix = prefix.value.trim();
    if (region.value.trim()) ep.region = region.value.trim();
    if (Number(quota.value) > 0) ep.quota_bytes = Math.round(Number(quota.value) * 1024 ** 3);
    if (lockMode.value) { ep.lock_mode = lockMode.value; ep.lock_days = Number(lockDays.value); }
    createDestination({
      name: name.value.trim(), plugin_type: "s3", endpoint: ep, throttle_bps: mbpsToBps(throttle.value),
      credentials: { access_key_id: keyId.value.trim(), secret_access_key: secret.value },
    }, err, save);
  } });
  return el("section", { className: "side-panel" },
    panelTitle("Новое хранилище: S3", "Ключи уходят в секреты под мастер-ключ и обратно не показываются."),
    field("Имя", name), field("Адрес (endpoint)", endpoint), field("Бакет", bucket), field("Префикс ключей", prefix),
    field("Регион", region), field("Квота бакета, ГБ", quota,
      el("div", { className: "hint" }, "Место через S3 не измерить: если у бакета есть квота, укажите — pre-flight будет считать от неё.")),
    field("Access key ID", keyId), field("Secret access key", secret),
    field("Ограничение скорости", el("div", { className: "inline-row" }, throttle, el("span", { className: "muted" }, "Мбит/с"))),
    field("Удаление копий", el("div", { className: "inline-row" }, lockMode, lockDays),
      el("div", { className: "hint" }, "Object Lock требует включённого на бакете lock (MinIO: mc mb --with-lock) — " +
        "включить его после создания бакета нельзя. Без блокировки копию может удалить любой, у кого есть ключи.")),
    err,
    el("div", { className: "side-actions" }, save, button("Отмена", { kind: "ghost-plain", onclick: closePanel })),
  );
}
