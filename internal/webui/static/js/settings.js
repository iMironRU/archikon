"use strict";
// Настройки (макеты D-Settings и M-Settings, §13.2): вкладки — самобэкап,
// passphrase, токены доступа, где искать базы, уведомления. Вкладка — в
// адресе: #/settings/<вкладка>.

const SETTINGS_TABS = {
  selfbackup: "Самобэкап", passphrase: "Passphrase", tokens: "Токены доступа", scan: "Где искать базы",
  db: "Связь с СУБД", notify: "Уведомления", access: "Доступ к панели",
};

async function renderSettings(tab, { soft = false } = {}) {
  tab = SETTINGS_TABS[tab] ? tab : "selfbackup";
  if (!soft) render(loading("Настройки"));
  let d;
  try {
    const [selfbackup, destinations, scan, channels, dbAliases, remote, autoUnlock, rpo] = await Promise.all([
      api("/settings/selfbackup"), api("/destinations"), api("/settings/scan").catch(() => null),
      api("/channels").catch(() => null), api("/settings/db-aliases").catch(() => null),
      api("/settings/remote").catch(() => null), api("/settings/auto-unlock").catch(() => null),
      api("/settings/rpo").catch(() => null),
    ]);
    // Токены видит только оператор: наблюдателю API отвечает 403.
    let tokens = null;
    try { tokens = await api("/tokens"); } catch (e) { if (e.status !== 403) throw e; }
    d = { selfbackup, destinations, scan, tokens, channels, dbAliases, remote, autoUnlock, rpo };
  } catch (e) {
    return handleLoadError(e);
  }

  const activeTokens = d.tokens ? d.tokens.filter((t) => !t.revoked_at).length : 0;
  const tabs = el("nav", { className: "tabs", role: "tablist" }, ...Object.entries(SETTINGS_TABS).map(([key, label]) => {
    const a = el("a", { href: routeHash("settings", key), role: "tab" }, label,
      key === "tokens" && d.tokens ? el("span", { className: "tab-count" }, String(activeTokens)) : "",
      key === "selfbackup" && !d.selfbackup.destination_id ? dot("danger") : "",
      key === "notify" && d.channels && !d.channels.governance_covered ? dot("warn") : "");
    if (key === tab) a.setAttribute("aria-selected", "true");
    return a;
  }));

  const body = {
    selfbackup: () => selfBackupTab(d),
    passphrase: () => passphraseTab(d.autoUnlock),
    tokens: () => tokensTab(d.tokens),
    scan: () => scanTab(d.scan),
    db: () => dbAliasesTab(d.dbAliases),
    notify: () => notifyTab(d.channels, d.rpo),
    access: () => accessTab(d.remote),
  }[tab]();

  render(el("div", { className: "screen settings" },
    screenHead("Настройки"), tabs, body,
    el("div", { className: "settings-foot" }, [`Архикон ${App.me?.version || "—"}`, App.me?.instance,
      `часовой пояс браузера ${Intl.DateTimeFormat().resolvedOptions().timeZone}`].filter(Boolean).join(" · ")),
  ), { soft });
  if (tab === "selfbackup") scheduleRefresh(d.selfbackup.running);
}

// ── Самобэкап ─────────────────────────────────────────────────────────────

// Без самобэкапа восстановление после потери сервера невозможно (§12.3):
// поэтому сначала статус — когда был последний и что лежит в хранилище.
function selfBackupTab(d) {
  const st = d.selfbackup;
  const destOf = (id) => d.destinations.find((x) => x.id === id);
  const failing = st.last_error && (!st.last_at || new Date(st.last_error_at) > new Date(st.last_at));
  const state = !st.destination_id ? ["Выключен", "danger"] : st.running ? ["Идёт сейчас", "warn"]
    : failing ? ["Не отработал", "danger"] : st.last_at ? ["Работает", "ok"] : ["Ещё не было", "warn"];

  const dst = destOf(st.destination_id);
  const info = st.destination_id ? kv(
    ["Куда", dst ? `${storageKind(dst.plugin_type)} · ${dst.name}` : st.destination_id],
    ["Период", `раз в ${fmtEvery(st.every)} · и сразу после смены passphrase`],
    ["Последний", st.last_at
      ? `${fmtShort(st.last_at)}${st.stored?.[0]?.size_bytes ? ` · ${fmtBytes(st.stored[0].size_bytes)}` : ""} · успешно`
      : "ещё не было"],
    ["Следующий", st.running ? "идёт сейчас" : st.next_at ? (new Date(st.next_at) <= new Date() ? "скоро" : fmtShort(st.next_at)) : "—"],
  ) : el("div", { className: "banner danger compact" }, icon("error", 20), el("div", { className: "banner-body" },
    el("div", { className: "banner-text" }, "Самобэкап не делается: после потери сервера восстановить Архикон будет не из чего — ни политик, ни ключей, ни списка копий.")));

  const panel = el("section", { className: "panel pad-l" },
    el("div", { className: "panel-head flat" }, el("h2", {}, "Самобэкап"), pill(state[0], state[1])),
    el("div", { className: "panel-text flush" }, "Копия настроек самого Архикона: политики, ключи, список копий. Без неё после потери сервера восстановить ничего не получится."),
    info,
    failing ? el("div", { className: "check-result flush danger" }, icon("error", 16), `Не отработал ${fmtAgo(st.last_error_at)}: ${st.last_error}`) : "",
    st.source === "env" ? el("div", { className: "hint" }, "Задано окружением службы (ARCHIKON_SELFBACKUP_*). Настройка здесь заменит его.") : "",
    canOperate() ? selfBackupForm(st, d.destinations) : "",
  );

  const stored = st.stored || [];
  const storedBytes = stored.reduce((n, s) => n + s.size_bytes, 0);
  const side = el("section", { className: "panel pad-l" },
    el("div", { className: "panel-head flat" }, el("h2", {}, "В хранилище"),
      stored.length ? el("span", { className: "muted" }, `${stored.length} ${plural(stored.length, ["самобэкап", "самобэкапа", "самобэкапов"])} · ${fmtBytes(storedBytes)}`) : ""),
    st.stored_error ? el("div", { className: "danger-text small" }, `Хранилище не читается: ${st.stored_error}`)
      : stored.length ? el("div", { className: "mini-list" }, ...stored.slice(0, 6).map((s) =>
          el("div", { className: "mini-row" }, el("span", {}, fmtShort(s.created_at)), el("span", { className: "muted" }, fmtBytes(s.size_bytes)))),
        stored.length > 6 ? el("div", { className: "hint" }, `… и ещё ${stored.length - 6}, самый старый — ${fmtDay(stored[stored.length - 1].created_at)}`) : "")
      : el("div", { className: "hint" }, st.destination_id ? "Самобэкапов в хранилище пока нет." : "Хранилище не выбрано."),
  );
  return el("div", { className: "settings-grid" }, panel, side);
}

function selfBackupForm(st, destinations) {
  const dest = el("select", {},
    el("option", { value: "" }, "— выключен —"),
    ...destinations.map((x) => el("option", { value: x.id, selected: x.id === st.destination_id }, `${x.name} (${storageKind(x.plugin_type)})`)));
  const periods = [["1h", "каждый час"], ["6h", "каждые 6 часов"], ["12h", "каждые 12 часов"], ["24h", "раз в сутки"]];
  const every = el("select", {}, ...periods.map(([v, t]) => el("option", { value: v, selected: v === (periods.some(([p]) => p === st.every) ? st.every : "24h") }, t)));
  const err = el("div", { className: "err" });

  const put = async (destination, period) => {
    err.textContent = "";
    try {
      await api("/settings/selfbackup", { method: "PUT", body: { destination_id: destination, every: destination ? period : "" } });
      toast(destination ? "Настройка самобэкапа сохранена" : "Самобэкап выключен");
      reroute({ soft: true });
    } catch (e) { err.textContent = e.message; }
  };
  const turnOff = async () => {
    const ok = await confirmDialog({
      title: "Выключить самобэкап?",
      text: "После потери сервера восстановить Архикон будет не из чего: ни политик, ни ключей, ни списка копий.",
      ok: "Выключить", danger: true, typed: "выключить",
    });
    if (ok) put("", "");
  };

  return el("div", { className: "inline-form" },
    el("div", { className: "inline-form-fields" }, labeled("Хранилище", dest), labeled("Период", every)),
    el("div", { className: "side-actions" },
      button("Сохранить", { kind: "primary", size: "md", onclick: () => (dest.value ? put(dest.value, every.value) : turnOff()) }),
      st.destination_id ? button("Сделать сейчас", { size: "md", onclick: async () => {
        try {
          await api("/settings/selfbackup/run", { method: "POST" });
          toast("Самобэкап запущен");
          setTimeout(() => reroute({ soft: true }), 1500);
        } catch (e) { toast(e.message, true); }
      } }) : "",
      st.destination_id ? button("Выключить…", { kind: "danger-outline", size: "md", onclick: turnOff }) : ""),
    err);
}

// ── Passphrase ────────────────────────────────────────────────────────────

// Последствия смены — до кнопки: переменная службы и прежние самобэкапы.
function passphraseTab(auto) {
  const current = el("input", { type: "password", autocomplete: "current-password", placeholder: "текущая фраза" });
  const next = el("input", { type: "password", autocomplete: "new-password", placeholder: "не короче 12 символов" });
  const repeat = el("input", { type: "password", autocomplete: "new-password", placeholder: "повторите" });
  const err = el("div", { className: "err" });
  const result = el("div");

  const change = button("Сменить фразу", { kind: "primary", onclick: async () => {
    err.textContent = "";
    result.replaceChildren();
    if ([...next.value].length < 12) { err.textContent = "Новая фраза — не короче 12 символов."; return; }
    if (next.value !== repeat.value) { err.textContent = "Повтор не совпадает."; return; }
    change.disabled = true;
    try {
      const res = await api("/instance/passphrase", { method: "PUT", body: { current: current.value, new: next.value } });
      current.value = next.value = repeat.value = "";
      // Итог — на экране, а не всплывающим: напоминание про переменную службы
      // должно остаться перед глазами, пока его не выполнили.
      result.replaceChildren(el("div", { className: "result ok" },
        el("div", { className: "result-head" }, el("span", { className: "result-badge ok" }, icon("check", 22)),
          el("div", {}, el("h1", {}, "Фраза сменена"), el("div", { className: "result-sub" }, `Самобэкап: ${res.selfbackup}.`))),
        el("div", { className: "result-text" }, el("b", {}, "Важно: "), res.reminder)));
    } catch (e) {
      err.textContent = e.status === 403 ? "Текущая фраза неверна." : e.message;
    }
    change.disabled = false;
  } });

  if (!canOperate()) {
    return el("section", { className: "panel pad-l" }, el("div", { className: "hint" }, "Менять фразу может только оператор."));
  }
  return el("div", { className: "settings-grid" },
    el("section", { className: "panel pad-l" },
      el("div", { className: "panel-head flat" }, el("h2", {}, "Смена passphrase")),
      labeled("Текущая фраза", current),
      el("div", { className: "inline-form-fields" }, labeled("Новая фраза", next), labeled("Ещё раз", repeat)),
      el("div", { className: "warn-note" }, "Фраза открывает все копии. После смены поменяйте ARCHIKON_PASSPHRASE у службы, иначе после перезапуска Архикон встанет в LOCKED и попросит фразу здесь."),
      err,
      el("div", { className: "side-actions" }, change),
      result),
    el("section", { className: "panel pad-l" },
      el("div", { className: "panel-head flat" }, el("h2", {}, "Что будет после смены")),
      el("ol", { className: "numbered" },
        el("li", {}, "Ключи копий перешифруются новой фразой, сами копии не трогаются."),
        el("li", {}, "Сразу снимется самобэкап с новой фразой."),
        el("li", {}, "Прежние самобэкапы открываются прежней фразой — её стоит сохранить, пока они хранятся."),
        el("li", {}, "Если новую фразу забыть, после перезапуска поможет только прежний самобэкап и прежняя фраза."))),
    autoUnlockCard(auto),
  );
}

// ── Токены ────────────────────────────────────────────────────────────────

// Кто может войти. Значение токена показывается один раз — в базе только хеш.
function tokensTab(tokens) {
  if (tokens === null) {
    return el("section", { className: "panel pad-l" }, el("div", { className: "hint" }, "Токены видит и выпускает только оператор."));
  }
  const issued = el("div");
  const form = el("div", { className: "inline-form", hidden: true });
  const name = el("input", { type: "text", placeholder: "например, телефон дежурного" });
  const role = el("select", {},
    el("option", { value: "viewer" }, "наблюдатель — только смотреть"),
    el("option", { value: "operator" }, "оператор — смотреть и менять"));
  const err = el("div", { className: "err" });
  const issue = button("Выпустить", { kind: "primary", size: "md", onclick: async () => {
    err.textContent = "";
    if (!name.value.trim()) { err.textContent = "Назовите токен — по имени его узнают в списке."; return; }
    try {
      const res = await api("/tokens", { method: "POST", body: { name: name.value.trim(), role: role.value } });
      name.value = "";
      form.hidden = true;
      issued.replaceChildren(issuedBanner(res));
    } catch (e) { err.textContent = e.message; }
  } });
  form.append(el("div", { className: "inline-form-fields" }, labeled("Имя", name), labeled("Роль", role)),
    el("div", { className: "side-actions" }, issue, button("Отмена", { kind: "ghost-plain", size: "md", onclick: () => { form.hidden = true; } })), err);

  const roleWord = (r) => (r === "operator" ? "оператор" : "наблюдатель");
  const nameCell = (t) => [t.name, t.current ? el("span", { className: "tag-you" }, "ЭТО ВЫ") : "",
    t.source === "env" ? el("span", { className: "tag-env" }, "из настроек сервера") : ""];
  const action = (t) => t.revoked_at ? el("span", { className: "muted" }, `отозван ${fmtDay(t.revoked_at)}`)
    : t.source === "env" ? el("span", { className: "muted" }, "не отзывается отсюда")
    : button(t.current ? "Отозвать…" : "Отозвать", { kind: "danger-outline", size: "sm", onclick: () => revokeToken(t) });
  const lastUse = (t) => (t.last_used_at ? fmtShort(t.last_used_at) : "ещё не входил");

  return el("section", { className: "panel pad-l" },
    el("div", { className: "panel-head flat" }, el("h2", {}, "Токены доступа"),
      el("span", { className: "muted" }, "видит и выпускает только оператор"),
      button("Выпустить токен", { kind: "primary", size: "md", onclick: () => { form.hidden = false; name.focus(); } })),
    issued, form,
    el("div", { className: "list phone-only" }, ...tokens.map((t) => el("div", { className: `item${t.revoked_at ? " revoked" : ""}` },
      dot(t.revoked_at ? "neutral" : "ok", true),
      el("span", { className: "grow" },
        el("span", { className: "item-title" }, ...nameCell(t)),
        el("span", { className: "item-sub" }, `${roleWord(t.role)} · ${t.source === "env" ? "конфиг службы" : `выпущен ${t.created_at ? fmtDay(t.created_at) : "—"}`} · ${lastUse(t)}`)),
      action(t)))),
    el("div", { className: "table-wrap desk-only" }, el("table", { className: "table" },
      el("thead", {}, el("tr", {}, ...["Имя", "Роль", "Выпущен", "Последний вход", "Откуда", ""].map((h, i) => el("th", { className: i === 5 ? "act" : "" }, h)))),
      el("tbody", {}, ...tokens.map((t) => el("tr", { className: t.revoked_at ? "revoked" : "" },
        el("td", {}, ...nameCell(t)),
        el("td", {}, roleWord(t.role)),
        el("td", {}, t.created_at ? fmtDay(t.created_at) : "—"),
        el("td", {}, t.current ? "сейчас" : lastUse(t)),
        el("td", { className: "muted" }, t.source === "env" ? "конфиг службы" : "интерфейс"),
        el("td", { className: "act" }, action(t))))))),
  );
}

function issuedBanner(res) {
  const code = el("code", { className: "token-value" }, res.token);
  return el("div", { className: "issued" },
    el("div", { className: "issued-text" },
      el("b", {}, `Токен «${res.name}» выпущен · ${res.role === "operator" ? "оператор" : "наблюдатель"}`),
      el("span", {}, "Показывается один раз. Скопируйте и передайте — после закрытия значение не восстановить.")),
    code,
    button("Скопировать", { size: "sm", onclick: async () => {
      try { await navigator.clipboard.writeText(res.token); toast("Скопировано"); }
      catch {
        const r = document.createRange(); r.selectNodeContents(code);
        getSelection().removeAllRanges(); getSelection().addRange(r);
        toast("Выделено — скопируйте вручную");
      }
    } }),
    button("Готово", { kind: "ghost-plain", size: "sm", onclick: () => reroute({ soft: true }) }));
}

async function revokeToken(t) {
  const ok = await confirmDialog({
    title: `Отозвать токен «${t.name}»?`,
    text: `Им больше нельзя будет войти.${t.current ? " Это токен, которым вы вошли: после отзыва придётся войти другим." : ""}`,
    ok: "Отозвать", danger: true,
  });
  if (!ok) return;
  try {
    await api(`/tokens/${t.id}`, { method: "DELETE" });
    toast("Токен отозван");
    if (t.current) { localStorage.removeItem("archikon_token"); location.reload(); return; }
    reroute({ soft: true });
  } catch (e) { toast(e.message, true); }
}

// ── Где искать базы ───────────────────────────────────────────────────────

// Сканер настраивается здесь (v1.24): настройка уходит в журнал намерений и
// главнее окружения службы (ARCHIKON_SCAN_* — пока настройку не сохраняли).
function scanTab(scan) {
  const SOURCE = { setting: "настроено здесь", env: "задано окружением службы", none: "не настроено" };
  const head = el("div", { className: "panel-head flat" }, el("h2", {}, "Где искать базы"),
    scan ? el("span", { className: "muted" }, SOURCE[scan.source] || scan.source) : "");
  if (!scan) return el("section", { className: "panel pad-l" }, head, el("div", { className: "hint" }, "Состояние сканера недоступно."));

  const found = scan.last_found;
  const lastRun = scan.last_run_at
    ? `Последний проход — ${fmtAgo(scan.last_run_at)}${found ? `, видно баз: ${found.seen}` : ""}.`
    : "Проходов ещё не было.";
  const summary = !scan.enabled
    ? el("div", { className: "warn-note" }, "Сканер выключен: новые базы сами не найдутся.")
    : el("div", { className: "panel-text flush" }, [scan.running ? "Ищу базы прямо сейчас." : `Сканер ищет базы раз в ${fmtEvery(scan.every)}.`, lastRun].join(" "));

  const KIND = {
    srvinfo: ["Реестр кластера 1С (srvinfo)", "клиент-серверные базы"],
    dirs: ["Каталоги с файловыми базами", "обход за *.1CD"],
    v8i: ["Списки баз клиентов 1С (ibases.v8i)", "подсказка, не инвентарь"],
  };
  const PROVIDER = { srvinfo: "srvinfo", dirs: "обход каталогов", v8i: "ibases.v8i" };
  const failures = scan.failures || {};
  const rows = [];
  const shown = new Set();
  for (const p of scan.providers || []) {
    const [title, sub] = KIND[p.kind] || [p.kind, ""];
    const paths = p.default ? ["стандартные пути"] : p.paths || [];
    const failed = Object.entries(failures).filter(([k]) => k.startsWith(PROVIDER[p.kind] || p.kind) || paths.includes(k));
    for (const [k] of failed) shown.add(k);
    rows.push(el("div", { className: "item scan-row" },
      dot(failed.length ? "warn" : "ok", true),
      el("span", { className: "grow" },
        el("span", { className: "item-title wrap" }, title),
        el("span", { className: "item-sub" }, [sub, paths.join(", ")].filter(Boolean).join(" · ")),
        ...failed.map(([, v]) => el("span", { className: "item-sub warn-text" }, v)))));
  }
  // Сбой, который не приписать ни одному источнику, — всё равно слепое пятно.
  for (const [k, v] of Object.entries(failures).filter(([k]) => !shown.has(k))) {
    rows.push(el("div", { className: "item scan-row" }, dot("warn", true),
      el("span", { className: "grow" }, el("span", { className: "item-title wrap" }, k), el("span", { className: "item-sub warn-text" }, v))));
  }

  const status = el("section", { className: "panel pad-l" }, head,
    summary,
    scan.last_error ? el("div", { className: "check-result flush danger" }, icon("error", 16), scan.last_error) : "",
    found ? el("div", { className: "hint" }, `Последний проход: новых ${found.new}, копий ${found.copies}, переездов ${found.moves}, перезаписей ${found.overwrites}, вопросов ${found.questions}, пропало ${found.missing}.`) : "",
    rows.length ? el("div", { className: "list" }, ...rows) : "",
    el("div", { className: "hint" }, "Если реестр кластера не удалось разобрать, сканер скажет об этом здесь и алертом — и не объявит базы кластера пропавшими."),
    canOperate() && scan.enabled ? el("div", { className: "side-actions" }, button("Искать сейчас", { size: "md", onclick: async () => {
      try {
        await api("/settings/scan/run", { method: "POST" });
        toast("Ищу базы");
        setTimeout(() => reroute({ soft: true }), 2500);
      } catch (e) { toast(e.message, true); }
    } })) : "",
  );
  return el("div", { className: "settings-grid" }, status, canOperate() ? scanForm(scan) : "");
}

// scanForm — где и как часто искать (v1.24). Пути — по одному в строке.
function scanForm(scan) {
  const c = scan.config || {};
  const lines = (a) => (a || []).join("\n");
  const parse = (ta) => ta.value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
  const periods = [["5m", "каждые 5 минут"], ["15m", "каждые 15 минут"], ["30m", "каждые 30 минут"], ["1h", "каждый час"], ["6h", "каждые 6 часов"], ["0", "выключен"]];
  if (c.every && !periods.some(([v]) => v === c.every)) periods.unshift([c.every, `раз в ${fmtEvery(c.every)}`]);
  const every = el("select", {}, ...periods.map(([v, label]) => el("option", { value: v, selected: v === (c.every || "15m") }, label)));
  const srvinfo = el("input", { type: "checkbox", checked: !!c.srvinfo });
  const srvPaths = el("textarea", { rows: 2, className: "mono-input", value: lines(c.srvinfo_paths),
    placeholder: "пусто — стандартные места:\n" + (scan.srvinfo_defaults || []).join("\n") });
  const v8i = el("input", { type: "checkbox", checked: !!c.v8i });
  const dirs = el("textarea", { rows: 3, className: "mono-input", value: lines(c.dirs), placeholder: "D:\\Bases\n\\\\nas\\1c" });
  const err = el("div", { className: "err" });
  // ras-серверы 1С — удалённое обнаружение кластеров (ras приоритет, шара — запасная).
  const rasRows = [];
  const rasList = el("div", { className: "list" });
  const rasAdd = (addr = "", user = "", pwd = "") => {
    const addrIn = el("input", { type: "text", className: "mono-input", value: addr, placeholder: "host:1545" });
    const userIn = el("input", { type: "text", className: "mono-input", value: user, placeholder: "администратор кластера" });
    const pwdIn = el("input", { type: "password", className: "mono-input", value: pwd, placeholder: "пароль" });
    const contents = el("div", { className: "hint", hidden: true });
    const probe = button("Содержимое", { kind: "secondary", size: "sm", onclick: async () => {
      probe.disabled = true; contents.hidden = false; contents.textContent = "Читаю…";
      try {
        const res = await api("/scan/ras-probe", { method: "POST", body: { address: addrIn.value.trim() } });
        const lines = [];
        for (const cl of res.clusters || []) { lines.push(`${cl.name} (${cl.host}):`); for (const b of cl.bases) lines.push(`  · ${b.name}`); }
        contents.textContent = lines.length ? lines.join("\n") : "Кластеров и баз не найдено.";
      } catch (e) { contents.textContent = e.message; }
      probe.disabled = false;
    } });
    const row = el("div", { className: "item scan-row" }, dot("ok", true),
      el("span", { className: "grow" },
        el("span", { className: "item-title wrap" }, addrIn),
        el("span", { className: "item-sub" }, [userIn, pwdIn])),
      probe,
      button("Убрать", { kind: "danger-outline", size: "sm", onclick: () => { rasRows.splice(rasRows.indexOf(entry), 1); row.remove(); } }));
    const entry = { addrIn, userIn, pwdIn };
    rasRows.push(entry);
    row.append(contents);
    rasList.append(row);
  };
  for (const r of (c.ras || [])) rasAdd(r.address, r.user, r.password);
  const subnet = el("input", { type: "text", className: "mono-input", value: "192.168.78.0/24", placeholder: "192.168.78.0/24" });
  const scanBtn = button("Сканировать сеть", { kind: "secondary", size: "md", onclick: async () => {
    scanBtn.disabled = true;
    try {
      const res = await api("/scan/ras-scan", { method: "POST", body: { subnet: subnet.value.trim() } });
      for (const h of (res.hosts || [])) rasAdd(h);
      toast(`Найдено ras-серверов: ${(res.hosts || []).length}`);
    } catch (e) { err.textContent = e.message; }
    scanBtn.disabled = false;
  } });
  const prevSrv = lines(c.srvinfo_paths);
  const srvWarn = el("div", { className: "warn-note", hidden: true },
    "Сменили каталог кластера — базы прежнего кластера сканер перестанет видеть и пометит пропавшими (копии встанут на паузу), если они больше нигде не найдутся.");
  srvPaths.addEventListener("input", () => { srvWarn.hidden = !srvinfo.checked || srvPaths.value.trim() === prevSrv.trim(); });

  const save = button("Сохранить", { kind: "primary", size: "md", onclick: async () => {
    err.textContent = "";
    const body = { every: every.value, srvinfo: srvinfo.checked, srvinfo_paths: srvinfo.checked ? parse(srvPaths) : [], v8i: v8i.checked, dirs: parse(dirs), ras: rasRows.map((r) => ({ address: r.addrIn.value.trim(), user: r.userIn.value.trim(), password: r.pwdIn.value })).filter((r) => r.address) };
    if (body.every !== "0" && !body.srvinfo && !body.v8i && !body.dirs.length && !body.ras.length) { err.textContent = "Отметьте хотя бы один источник — или выберите «выключен»."; return; }
    save.disabled = true;
    try {
      await api("/settings/scan", { method: "PUT", body });
      toast(body.every === "0" ? "Поиск баз выключен" : "Настройка поиска сохранена — действует со следующего прохода");
      reroute({ soft: true });
    } catch (e) { err.textContent = e.message; save.disabled = false; }
  } });

  return el("section", { className: "panel pad-l" },
    el("div", { className: "panel-head flat" }, el("h2", {}, "Настройка")),
    scan.source === "env" ? el("div", { className: "hint" }, "Сейчас действует окружение службы (ARCHIKON_SCAN_*). Сохранённая здесь настройка заменит его; перезапуск не нужен.") : "",
    labeled("Как часто", every),
    el("label", { className: "check" }, srvinfo, "Реестр кластера 1С — клиент-серверные базы"),
    field("Каталог данных кластера (srvinfo)", srvPaths, el("div", { className: "hint" }, "По одному пути в строке. Нужен доступ к каталогу: Архикон на сервере 1С или каталог открыт шарой.")),
    srvWarn,
    el("label", { className: "check" }, v8i, "Списки баз клиентов 1С (ibases.v8i) — подсказка: сразу видно пути файловых баз"),
    field("Каталоги с файловыми базами", dirs, el("div", { className: "hint" },
      "По одному в строке: диск или шара. Обход ищет *.1CD. Убрали каталог — его базы не объявляются пропавшими: там просто перестали искать.")),
    field("Серверы 1С (ras)", el("div", {}, rasList,
      el("div", { className: "hint" }, "Удалённое обнаружение кластеров по порту 1545 — без доступа к каталогу srvinfo, работает и с Linux-серверами. Полные параметры баз — под учёткой администратора кластера: консоль кластера 1С → «Администраторы кластера» → добавить пользователя (или rac: cluster admin)."),
      el("div", { className: "side-actions" }, subnet, scanBtn, button("Добавить", { kind: "secondary", size: "md", onclick: () => rasAdd() })))),
    err,
    el("div", { className: "side-actions" }, save),
  );
}

// ── Связь с СУБД (v1.33) ──────────────────────────────────────────────────

// Алиасы — единственное место, где оператор говорит, где на самом деле стоит
// СУБД. Нужны там, где 1С пишет имя, которое из сегмента Архикона не
// резолвится (NetBIOS без DNS, старый сервер, другой порт). Алиас главнее
// хоста реестра кластера и адреса из реестра.
function dbAliasesTab(data) {
  const head = el("div", { className: "panel-head flat" }, el("h2", {}, "Связь с СУБД"),
    data ? el("span", { className: "muted" }, data.source === "setting" ? "настроено здесь" : "не настроено") : "");
  if (!data) {
    return el("section", { className: "panel pad-l" }, head,
      el("div", { className: "hint" }, "Настройка недоступна."));
  }

  const rows = [];
  const list = el("div", { className: "list" });
  const err = el("div", { className: "err" });

  const addRow = (name = "", target = "") => {
    const nameInput = el("input", { type: "text", className: "mono-input", value: name, placeholder: "имя из реестра 1С, напр. WIN-OLD-SQL" });
    const addrInput = el("input", { type: "text", className: "mono-input", value: target, placeholder: "host[:порт], напр. 192.168.78.121:1433" });
    const row = el("div", { className: "item scan-row" }, dot("ok", true),
      el("span", { className: "grow" },
        el("span", { className: "item-title wrap" }, nameInput),
        el("span", { className: "item-sub" }, addrInput)),
      button("Убрать", { kind: "danger-outline", size: "sm", onclick: () => {
        rows.splice(rows.indexOf(entry), 1);
        row.remove();
      } }));
    const entry = { nameInput, addrInput };
    rows.push(entry);
    list.append(row);
  };

  for (const [name, target] of Object.entries(data.aliases || {})) addRow(name, target);

  const save = button("Сохранить", { kind: "primary", size: "md", onclick: async () => {
    err.textContent = "";
    const aliases = {};
    for (const { nameInput, addrInput } of rows) {
      const name = nameInput.value.trim();
      const target = addrInput.value.trim();
      if (!name && !target) continue;
      if (!name) { err.textContent = "У алиаса должно быть имя — как его пишет 1С."; return; }
      if (target && /\s/.test(target) && !/port=/i.test(target)) {
        err.textContent = `«${target}» — не адрес: нужен host или host:порт.`;
        return;
      }
      aliases[name] = target;
    }
    save.disabled = true;
    try {
      await api("/settings/db-aliases", { method: "PUT", body: { aliases } });
      toast(Object.keys(aliases).length ? "Алиасы сохранены" : "Алиасы убраны");
      reroute({ soft: true });
    } catch (e) { err.textContent = e.message; save.disabled = false; }
  } });

  return el("section", { className: "panel pad-l" }, head,
    el("div", { className: "panel-text flush" },
      "Если 1С пишет адрес СУБД, который из сети Архикона не открывается (старое имя, NetBIOS без DNS, другой порт), задайте перевод: имя → реальный адрес. ",
      "Алиас главнее и хоста реестра кластера, и адреса из реестра — он же виден в карточке базы в строке «Как получен»."),
    list,
    canOperate() ? el("div", { className: "side-actions" },
      button("Добавить", { kind: "secondary", size: "md", onclick: () => addRow() }), save) : "",
    err,
  );
}

// ── Уведомления ───────────────────────────────────────────────────────────

// Каналы уведомлений (мастер §11, v1.26): почта, Telegram, MAX. Канал
// подписан на классы алертов; рассылает ядро, повторяет при сбоях.
const NotifyUI = { form: null }; // null | { kind: "new" | "email" | "telegram" | "max" | "edit", id? }
const CHANNEL_KINDS = { email: "Почта", telegram: "Telegram", max: "MAX", webhook: "Webhook (локальный адрес)" };
const CLASS_WORDS = [["OPERATIONAL", "Операционные", "сломалось или скоро сломается — дежурному"],
  ["GOVERNANCE", "Governance", "данные оказались там, где их не было, — ответственному за ПДн и ИБ"],
  ["INFO", "Инфо", "факты без действий — админу"]];

function notifyTab(data, rpo) {
  const head = el("div", { className: "panel-head flat" }, el("h2", {}, "Уведомления"),
    canOperate() && !NotifyUI.form ? button("Добавить канал", { kind: "primary", size: "md", onclick: () => { NotifyUI.form = { kind: "new" }; reroute({ soft: true }); } }) : "");
  if (!data) return el("section", { className: "panel pad-l" }, head, el("div", { className: "hint" }, "Список каналов недоступен."));
  const channels = data.channels || [];
  const form = NotifyUI.form ? channelForm(NotifyUI.form, channels) : null;
  return el("section", { className: "panel pad-l" }, head,
    el("div", { className: "panel-text flush" }, "Куда Архикон пишет об алертах. Канал подписан на классы: дежурному — операционные, ответственному за ИБ — governance. Сбой доставки — повтор позже; копии от этого не страдают."),
    !data.governance_covered ? el("div", { className: "warn-note" },
      "События governance — копия персональных данных в новом месте, база затёрта восстановлением — сейчас никому не уходят. Подпишите на них канал ответственного за ИБ.") : "",
    form || "",
    channels.length ? el("div", { className: "list" }, ...channels.map(channelRow))
      : !form ? el("div", { className: "hint" }, "Каналов пока нет: алерты видны только в интерфейсе.") : "",
    rpoCard(rpo),
  );
}

// rpoCard — когда сообщать, что копий нет (v1.49).
//
// Проверка тишины была всегда, но порог 48 часов жил в коде. Восемь дней без
// копий на стенде прошли незамеченными — и в том числе поэтому порог теперь
// виден и меняется здесь, а не в исходниках.
function rpoCard(rpo) {
  if (!rpo || !canOperate()) return "";
  const hours = el("input", { type: "number", min: 0, max: 8760, step: 1, value: rpo.hours || 0 });
  const result = el("div", { className: "check-result flush", hidden: true });
  const save = button("Сохранить", { kind: "secondary", size: "md", onclick: async () => {
    result.hidden = false; result.className = "check-result flush"; result.textContent = "сохраняю…";
    try {
      const r = await api("/settings/rpo", { method: "PUT", body: { hours: Number(hours.value) || 0 } });
      result.className = "check-result flush ok";
      result.textContent = r.hours ? `Готово: сообщать, если копий нет больше ${r.effective} ч.` : `Готово: значение по умолчанию — ${r.effective} ч.`;
      reroute({ soft: true });
    } catch (e) {
      result.className = "check-result flush danger";
      result.textContent = e.message;
    }
  } });
  return el("div", { className: "panel-sub" },
    el("div", { className: "panel-head flat" }, el("h3", {}, "Если копий давно нет")),
    el("div", { className: "hint flush" },
      `Алерт «база давно не копировалась» поднимается, когда успешной копии нет дольше указанного срока. 0 — по умолчанию (${rpo.default} ч).`),
    el("div", { className: "inline-form" }, labeled("Часов", hours), save),
    result);
}

function channelWhere(c) {
  const cfg = c.config || {};
  switch (c.plugin_type) {
    case "email": return `${(cfg.to || []).join(", ")} · через ${cfg.host || "?"}${cfg.tls === "none" ? " · без шифрования" : ""}`;
    case "telegram": return `чат ${cfg.chat_id ?? "?"}${cfg.thread_id ? ` · тема ${cfg.thread_id}` : ""}${cfg.api_url ? ` · ${cfg.api_url}` : ""}${cfg.proxy ? ` · через прокси ${cfg.proxy.replace(/^\w+:\/\//, "")}` : ""}`;
    case "max": return cfg.chat_id != null ? `чат ${cfg.chat_id}` : `пользователь ${cfg.user_id}`;
  }
  return "";
}

function channelRow(c) {
  const d = c.delivery || {};
  const tone = !c.enabled ? "neutral" : d.failed || d.last_error ? "warn" : "ok";
  const subs = CLASS_WORDS.filter(([k]) => (c.subscribed_classes || []).includes(k)).map(([, w]) => w);
  const result = el("div", { className: "check-result flush", hidden: true });
  const act = (label, onclick, kind = "outline") => button(label, { kind, size: "sm", onclick });
  const test = act("Проверить", async () => {
    result.hidden = false; result.className = "check-result flush"; result.textContent = "отправляю проверочное…";
    try {
      const r = await api(`/channels/${c.id}/test`, { method: "POST" });
      result.className = `check-result flush ${r.ok ? "ok" : "danger"}`;
      result.replaceChildren(icon(r.ok ? "check" : "error", 16), r.ok ? "проверочное сообщение отправлено — посмотрите, дошло ли" : r.error);
    } catch (e) { result.className = "check-result flush danger"; result.textContent = e.message; }
  });
  const toggle = act(c.enabled ? "Выключить" : "Включить", async () => {
    try {
      await api(`/channels/${c.id}`, { method: "PUT", body: { name: c.name, config: c.config, subscribed_classes: c.subscribed_classes, enabled: !c.enabled } });
      toast(c.enabled ? "Канал выключен" : "Канал включён — получит алерты с этого момента");
      reroute({ soft: true });
    } catch (e) { toast(e.message, true); }
  });
  const del = act("Удалить", async () => {
    const ok = await confirmDialog({ title: `Удалить канал «${c.name}»?`, text: "Алерты перестанут туда уходить, секреты канала сотрутся.", ok: "Удалить", danger: true });
    if (!ok) return;
    try { await api(`/channels/${c.id}`, { method: "DELETE" }); toast("Канал удалён"); reroute({ soft: true }); } catch (e) { toast(e.message, true); }
  }, "ghost-plain");
  return el("div", { className: "item channel-row" },
    dot(tone, true),
    el("span", { className: "grow" },
      el("span", { className: "item-title wrap" }, `${c.name} · ${CHANNEL_KINDS[c.plugin_type] || c.plugin_type}`, c.enabled ? "" : " (выключен)"),
      el("span", { className: "item-sub" }, channelWhere(c)),
      el("span", { className: "item-sub" }, subs.length ? `Получает: ${subs.join(", ")}` : "Ни на что не подписан"),
      el("span", { className: "item-sub" }, [`за сутки отправлено ${d.sent_24h || 0}`, d.pending ? `ждут повтора ${d.pending}` : "", d.failed ? `не доставлено ${d.failed}` : "",
        d.last_sent_at ? `последнее — ${fmtAgo(d.last_sent_at)}` : ""].filter(Boolean).join(" · ")),
      d.last_error ? el("span", { className: "item-sub warn-text" }, `Ошибка доставки: ${d.last_error}`) : "",
      result,
      canOperate() ? el("span", { className: "row-actions" }, test,
        act("Изменить", () => { NotifyUI.form = { kind: "edit", id: c.id }; reroute({ soft: true }); }), toggle, del) : ""));
}

// channelForm — новый канал (выбор вида, затем поля) или правка.
function channelForm(f, channels) {
  const close = () => { NotifyUI.form = null; reroute({ soft: true }); };
  if (f.kind === "new") {
    const choice = (kind, text) => el("button", { type: "button", className: "choice-card", onclick: () => { NotifyUI.form = { kind }; reroute({ soft: true }); } },
      el("span", { className: "choice-card-body" }, el("span", { className: "choice-card-title" }, CHANNEL_KINDS[kind]), el("span", { className: "choice-card-text" }, text)),
      icon("chevronRight", 18, "muted"));
    return el("div", { className: "inline-form" },
      el("div", { className: "choice-cards" }, choice("email", "SMTP-сервер: свой, Яндекс, Mail.ru, корпоративный"),
        choice("telegram", "бот пишет в чат, группу или канал"), choice("max", "бот мессенджера MAX пишет в чат")),
      el("div", { className: "side-actions" }, button("Отмена", { kind: "ghost-plain", size: "md", onclick: close })));
  }
  const existing = f.kind === "edit" ? channels.find((c) => c.id === f.id) : null;
  const kind = existing ? existing.plugin_type : f.kind;
  const cfg = existing?.config || {};
  const text = (value = "", placeholder = "", cls = "") => el("input", { type: "text", value: value ?? "", placeholder, className: cls, autocomplete: "off" });
  const pw = (placeholder) => el("input", { type: "password", autocomplete: "new-password", placeholder: existing ? "без изменений" : placeholder });
  const name = text(existing?.name || { email: "Почта дежурного", telegram: "Telegram дежурного", max: "MAX дежурного" }[kind]);
  const subs = CLASS_WORDS.map(([k, w, hint]) => {
    const box = el("input", { type: "checkbox", checked: existing ? (existing.subscribed_classes || []).includes(k) : k === "OPERATIONAL" });
    box.dataset.cls = k;
    return { box, node: el("label", { className: "check" }, box, `${w} — ${hint}`) };
  });

  let fields = [], config = () => ({}), creds = () => null;
  if (kind === "email") {
    const host = text(cfg.host, "smtp.yandex.ru"), port = el("input", { type: "number", min: "1", max: "65535", value: cfg.port || "", placeholder: "по умолчанию", className: "num-input" });
    const tls = el("select", {}, ...[["starttls", "STARTTLS (порт 587)"], ["tls", "TLS сразу (порт 465)"], ["none", "без шифрования (только внутри сети, без пароля)"]]
      .map(([v, t]) => el("option", { value: v, selected: (cfg.tls || "starttls") === v }, t)));
    const insecure = el("input", { type: "checkbox", checked: !!cfg.tls_insecure });
    const from = text(cfg.from, "archikon@example.ru"), to = el("textarea", { rows: 2, value: (cfg.to || []).join("\n"), placeholder: "дежурный@example.ru" });
    const user = text("", existing ? "без изменений" : "логин SMTP (часто — сам адрес)"), password = pw("пароль приложения");
    fields = [el("div", { className: "two" }, field("SMTP-сервер", host), field("Порт", port)), field("Шифрование", tls, el("label", { className: "check" }, insecure, "принимать самоподписанный сертификат")),
      field("От кого", from), field("Кому — по одному в строке", to), el("div", { className: "two" }, field("Логин", user), field("Пароль", password)),
      el("div", { className: "hint" }, "Для Яндекса и Mail.ru нужен пароль приложения, а не пароль от ящика.")];
    config = () => {
      const c = { host: host.value.trim(), tls: tls.value, from: from.value.trim(), to: to.value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean) };
      if (Number(port.value) > 0) c.port = Number(port.value);
      if (tls.value !== "none" && insecure.checked) c.tls_insecure = true;
      return c;
    };
    creds = () => (user.value.trim() || password.value ? { user: user.value.trim(), password: password.value } : null);
  } else if (kind === "telegram") {
    const chat = text(cfg.chat_id, "-1001234567890 или @channel"), thread = el("input", { type: "number", min: "0", value: cfg.thread_id || "", className: "num-input", placeholder: "нет" });
    const apiURL = text(cfg.api_url, "https://api.telegram.org"), silent = el("input", { type: "checkbox", checked: !!cfg.silent });
    // Прокси: в РФ api.telegram.org часто недоступен, и без туннеля канал молчит.
    const proxy = text(cfg.proxy, "socks5://10.0.0.5:1080 или http://10.0.0.6:3128");
    const token = pw("123456:ABC… от @BotFather");
    fields = [field("Токен бота", token, el("div", { className: "hint" }, "Создайте бота у @BotFather, добавьте его в чат и напишите в чат что-нибудь.")),
      el("div", { className: "two" }, field("Чат", chat), field("Тема форума", thread)),
      field("Адрес Bot API", apiURL, el("div", { className: "hint" }, "Пусто — api.telegram.org. Свой сервер Bot API — если он у вас есть.")),
      field("Прокси", proxy, el("div", { className: "hint" },
        "Нужен там, где api.telegram.org недоступен (в РФ — обычное дело). Поддерживаются socks5:// и http://. "
        + "Логин и пароль можно указать в адресе — тогда токен придётся ввести заново, потому что секреты хранятся вместе.")),
      el("label", { className: "check" }, silent, "без звука")];
    config = () => {
      const c = { chat_id: chat.value.trim() };
      if (Number(thread.value) > 0) c.thread_id = Number(thread.value);
      if (apiURL.value.trim()) c.api_url = apiURL.value.trim();
      // Адрес без учётных данных — не секрет: живёт в описании канала.
      const p = proxy.value.trim();
      if (p && !p.includes("@")) c.proxy = p;
      if (silent.checked) c.silent = true;
      return c;
    };
    creds = () => {
      const t = token.value.trim(), p = proxy.value.trim();
      const out = {};
      if (t) out.token = t;
      // Прокси с логином и паролем — секрет: только в S_Secrets.
      if (p && p.includes("@")) out.proxy = p;
      return Object.keys(out).length ? out : null;
    };
  } else if (kind === "max") {
    const target = el("select", {}, el("option", { value: "chat", selected: cfg.user_id == null }, "в чат"), el("option", { value: "user", selected: cfg.user_id != null }, "пользователю"));
    const id = el("input", { type: "number", value: cfg.chat_id ?? cfg.user_id ?? "", className: "num-input wide", placeholder: "идентификатор" });
    const apiURL = text(cfg.api_url, "https://platform-api2.max.ru"), token = pw("токен бота MAX");
    fields = [field("Токен бота", token), el("div", { className: "two" }, field("Куда", target), field("Идентификатор чата или пользователя", id)),
      field("Адрес Bot API", apiURL, el("div", { className: "hint" }, "Пусто — platform-api2.max.ru. На сервере Архикона нужен корневой сертификат НУЦ Минцифры, иначе подключение не пройдёт проверку."))];
    config = () => {
      const c = {};
      c[target.value === "user" ? "user_id" : "chat_id"] = Number(id.value);
      if (apiURL.value.trim()) c.api_url = apiURL.value.trim();
      return c;
    };
    creds = () => (token.value.trim() ? { token: token.value.trim() } : null);
  }

  const err = el("div", { className: "err" });
  const result = el("div", { className: "check-result flush", hidden: true });
  const classes = () => subs.filter((s) => s.box.checked).map((s) => s.box.dataset.cls);
  const probe = button("Отправить проверочное", { size: "md", onclick: async () => {
    err.textContent = "";
    const c = creds();
    if (!c && existing) {
      // Секреты уже сохранены — проверяем канал как есть (правки описания ещё не сохранены).
      result.hidden = false; result.className = "check-result flush"; result.textContent = "отправляю…";
      try {
        const r = await api(`/channels/${existing.id}/test`, { method: "POST" });
        result.className = `check-result flush ${r.ok ? "ok" : "danger"}`;
        result.replaceChildren(icon(r.ok ? "check" : "error", 16), r.ok ? "отправлено (с сохранённым описанием) — посмотрите, дошло ли" : r.error);
      } catch (e) { result.className = "check-result flush danger"; result.textContent = e.message; }
      return;
    }
    result.hidden = false; result.className = "check-result flush"; result.textContent = "отправляю…";
    try {
      const r = await api("/channels/probe", { method: "POST", body: { plugin_type: kind, config: config(), credentials: c } });
      result.className = `check-result flush ${r.ok ? "ok" : "danger"}`;
      result.replaceChildren(icon(r.ok ? "check" : "error", 16), r.ok ? "отправлено — посмотрите, дошло ли" : r.error);
    } catch (e) { result.className = "check-result flush danger"; result.textContent = e.message; }
  } });
  const save = button("Сохранить", { kind: "primary", size: "md", onclick: async () => {
    err.textContent = "";
    const body = { name: name.value.trim(), plugin_type: kind, config: config(), subscribed_classes: classes() };
    const c = creds();
    if (!existing && !c && kind !== "email") { err.textContent = "Нужен токен бота."; return; }
    save.disabled = true;
    try {
      if (existing) {
        body.enabled = existing.enabled;
        await api(`/channels/${existing.id}`, { method: "PUT", body });
        if (c) await api(`/channels/${existing.id}/access`, { method: "PUT", body: { credentials: c } });
        toast("Канал сохранён");
      } else {
        body.credentials = c;
        await api("/channels", { method: "POST", body });
        toast("Канал заведён — получит алерты с этого момента");
      }
      close();
    } catch (e) { err.textContent = e.message; save.disabled = false; }
  } });
  return el("div", { className: "inline-form" },
    el("h3", {}, existing ? `Канал «${existing.name}»` : `Новый канал: ${CHANNEL_KINDS[kind]}`),
    field("Имя", name),
    field("Что отправлять", ...subs.map((s) => s.node)),
    ...fields,
    err, result,
    el("div", { className: "side-actions" }, save, probe, button("Отмена", { kind: "ghost-plain", size: "md", onclick: close })));
}

// ── Доступ к панели ────────────────────────────────────────────────────────

// accessTab — открыть панель для сети (v1.48).
//
// По умолчанию Архикон слушает только себя. Рабочее место оператора — не
// сервер, поэтому доступ открывается осознанно: либо всему, кого пустит
// файрвол, либо перечисленным адресам. Служба при этом пишет правило файрвола
// и держит гейт в API — «выключено» значит 403, а не тишину в сети.
function accessTab(ra) {
  if (!ra) {
    return el("section", { className: "panel pad-l" },
      el("div", { className: "hint" }, "Состояние доступа недоступно."));
  }
  const loopback = !ra.listen || /^127\.|^\[::1\]/.test(ra.listen);
  const enabled = el("input", { type: "checkbox", checked: !!ra.enabled });
  const allow = el("textarea", { rows: 3, placeholder: "192.168.78.253\n192.168.78.0/24",
    value: (ra.allow || []).join("\n") });
  const result = el("div", { className: "check-result flush", hidden: true });

  const state = ra.enabled ? ["Открыт", "ok"] : ["Только с этой машины", "neutral"];
  const save = button("Применить", { kind: "primary", size: "md", onclick: async () => {
    result.hidden = false; result.className = "check-result flush"; result.textContent = "применяю…";
    const list = allow.value.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
    try {
      const r = await api("/settings/remote", { method: "PUT", body: { enabled: enabled.checked, allow: list } });
      result.className = "check-result flush ok";
      const parts = [r.enabled ? "Доступ открыт" : "Доступ закрыт"];
      if (r.enabled && r.listen) parts.push(`адрес панели: http://${r.listen}/`);
      if (r.firewall_error) parts.push(`правило файрвола не применено: ${r.firewall_error}`);
      if (r.restarted) parts.push(`служба перезапускается и через несколько секунд слушает ${r.listen} — откройте панель по этому адресу`);
      if (r.restart_required) parts.push("служба слушает только 127.0.0.1 — нужен перезапуск службы, иначе из сети не подключиться");
      result.textContent = parts.join(" · ");
      reroute({ soft: true });
    } catch (e) {
      result.className = "check-result flush danger";
      result.textContent = e.message;
    }
  } });

  return el("section", { className: "panel pad-l" },
    el("div", { className: "panel-head flat" }, el("h2", {}, "Доступ к панели"),
      statusText(state[0], state[1])),
    el("div", { className: "panel-text flush" },
      "Сейчас панель слушает " + (ra.listen || "127.0.0.1:8787") + ". Открыть её для других машин можно здесь: "
      + "Архикон создаст правило файрвола и разрешит вход только перечисленным адресам."),
    el("div", { className: "form-field" },
      el("label", { className: "check" }, enabled, "Разрешить вход в панель из сети")),
    el("div", { className: "form-field" },
      el("div", { className: "form-label" }, "Кому можно — по одному в строке"),
      allow,
      el("div", { className: "hint" },
        "Адрес или подсеть (192.168.78.253, 192.168.78.0/24). Пусто — доступ открыт любому, "
        + "кого пустит файрвол; так делают в больших сетях, и тогда границу держите вы.")),
    enabled.checked && loopback ? el("div", { className: "warn-note" },
      "Служба запущена с адресом 127.0.0.1: из сети к панели не подключиться, сколько правил ни пиши. "
      + "Чтобы открыть доступ, перезапустите службу с -listen 0.0.0.0:8787 (это делает установщик: "
      + "archikon.ps1 access -Allow 192.168.78.253).") : "",
    el("div", { className: "warn-note" },
      "Соединение идёт по HTTP: внутри вашей сети пароль-фраза и токен видны тому, кто слушает трафик. "
      + "Вход всё равно требует passphrase и токен оператора."),
    result,
    el("div", { className: "side-actions" }, save),
  );
}

// autoUnlockCard — запуск службы без оператора (v1.49).
//
// Служба после перезапуска встаёт в LOCKED, а в LOCKED планировщик не работает:
// копии не делаются молча, пока кто-нибудь не откроет панель. На стенде так
// прошло восемь дней. Галочка решает это честно и с оговоркой: фраза ляжет на
// диск запечатанной DPAPI, то есть доступна тому, у кого права администратора.
function autoUnlockCard(st) {
  if (!st) return el("section", { className: "panel pad-l" }, el("div", { className: "hint" }, "Состояние неизвестно."));
  if (!st.supported) {
    return el("section", { className: "panel pad-l" },
      el("div", { className: "panel-head flat" }, el("h2", {}, "Запуск службы")),
      el("div", { className: "hint" },
        "Здесь не Windows: фразу при старте подаёт менеджер служб (systemd, launchd), а не Архикон."));
  }
  const enabled = el("input", { type: "checkbox", checked: !!st.enabled });
  const phrase = el("input", { type: "password", autocomplete: "current-password", placeholder: "фраза шифрования" });
  const result = el("div", { className: "check-result flush", hidden: true });
  const save = button("Применить", { kind: "primary", size: "md", onclick: async () => {
    result.hidden = false;
    result.className = "check-result flush";
    result.textContent = "применяю…";
    try {
      const r = await api("/settings/auto-unlock", {
        method: "PUT", body: { enabled: enabled.checked, passphrase: enabled.checked ? phrase.value : "" },
      });
      phrase.value = "";
      result.className = "check-result flush ok";
      result.textContent = r.enabled
        ? "Включено: служба разблокируется сама при старте — копии пойдут без оператора."
        : "Выключено: после перезапуска служба встанет в LOCKED и будет ждать фразу.";
      reroute({ soft: true });
    } catch (e) {
      result.className = "check-result flush danger";
      result.textContent = e.message;
    }
  } });

  return el("section", { className: "panel pad-l" },
    el("div", { className: "panel-head flat" }, el("h2", {}, "Запуск службы"),
      statusText(st.enabled ? "Разблокируется сама" : "Нужен оператор", st.enabled ? "ok" : "warn")),
    el("div", { className: "panel-text flush" },
      "После перезапуска служба не может расшифровать копии без фразы и встаёт в LOCKED. "
      + "В LOCKED планировщик не работает — копии не делаются, и узнать об этом можно только открыв панель."),
    el("div", { className: "form-field" },
      el("label", { className: "check" }, enabled, "Разблокировать при старте на этой машине")),
    el("div", { className: "form-field" },
      el("div", { className: "form-label" }, "Фраза для хранения"),
      phrase,
      el("div", { className: "hint" },
        "Нужна при включении: без неё хранить нечего. Фраза проверяется и запечатывается DPAPI Windows — "
        + "ключ машины, а не файл с паролем рядом с базой.")),
    el("div", { className: "warn-note" },
      "Кто имеет права администратора и доступ к диску — тот фразу достанет. Это цена того, "
      + "что копии идут без человека; если такая цена не годится, оставьте выключенным и разблокируйте вручную."),
    result,
    el("div", { className: "side-actions" }, save),
  );
}
