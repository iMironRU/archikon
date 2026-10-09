"use strict";
// Настройки (макеты D-Settings и M-Settings, §13.2): вкладки — самобэкап,
// passphrase, токены доступа, где искать базы, уведомления. Вкладка — в
// адресе: #/settings/<вкладка>.

const SETTINGS_TABS = {
  selfbackup: "Самобэкап", passphrase: "Passphrase", tokens: "Токены доступа", scan: "Где искать базы", notify: "Уведомления",
};

async function renderSettings(tab, { soft = false } = {}) {
  tab = SETTINGS_TABS[tab] ? tab : "selfbackup";
  if (!soft) render(loading("Настройки"));
  let d;
  try {
    const [selfbackup, destinations, scan] = await Promise.all([
      api("/settings/selfbackup"), api("/destinations"), api("/settings/scan").catch(() => null),
    ]);
    // Токены видит только оператор: наблюдателю API отвечает 403.
    let tokens = null;
    try { tokens = await api("/tokens"); } catch (e) { if (e.status !== 403) throw e; }
    d = { selfbackup, destinations, scan, tokens };
  } catch (e) {
    return handleLoadError(e);
  }

  const activeTokens = d.tokens ? d.tokens.filter((t) => !t.revoked_at).length : 0;
  const tabs = el("nav", { className: "tabs", role: "tablist" }, ...Object.entries(SETTINGS_TABS).map(([key, label]) => {
    const a = el("a", { href: routeHash("settings", key), role: "tab" }, label,
      key === "tokens" && d.tokens ? el("span", { className: "tab-count" }, String(activeTokens)) : "",
      key === "selfbackup" && !d.selfbackup.destination_id ? dot("danger") : "");
    if (key === tab) a.setAttribute("aria-selected", "true");
    return a;
  }));

  const body = {
    selfbackup: () => selfBackupTab(d),
    passphrase: () => passphraseTab(),
    tokens: () => tokensTab(d.tokens),
    scan: () => scanTab(d.scan),
    notify: () => notifyTab(),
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
function passphraseTab() {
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
  const prevSrv = lines(c.srvinfo_paths);
  const srvWarn = el("div", { className: "warn-note", hidden: true },
    "Сменили каталог кластера — базы прежнего кластера сканер перестанет видеть и пометит пропавшими (копии встанут на паузу), если они больше нигде не найдутся.");
  srvPaths.addEventListener("input", () => { srvWarn.hidden = !srvinfo.checked || srvPaths.value.trim() === prevSrv.trim(); });

  const save = button("Сохранить", { kind: "primary", size: "md", onclick: async () => {
    err.textContent = "";
    const body = { every: every.value, srvinfo: srvinfo.checked, srvinfo_paths: srvinfo.checked ? parse(srvPaths) : [], v8i: v8i.checked, dirs: parse(dirs) };
    if (body.every !== "0" && !body.srvinfo && !body.v8i && !body.dirs.length) { err.textContent = "Отметьте хотя бы один источник — или выберите «выключен»."; return; }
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
    err,
    el("div", { className: "side-actions" }, save),
  );
}

// ── Уведомления ───────────────────────────────────────────────────────────

function notifyTab() {
  return el("section", { className: "panel pad-l" },
    el("div", { className: "panel-head flat" }, el("h2", {}, "Уведомления"), pill("появится позже", "neutral")),
    el("div", { className: "panel-text flush" }, "Каналы, в которые Архикон будет писать об алертах, и какие классы алертов туда отправлять. Пока алерты видны только в интерфейсе."),
    el("div", { className: "list muted-list" }, ...["Почта", "Telegram", "MAX"].map((n) =>
      el("div", { className: "item" }, el("span", { className: "grow item-title" }, n), el("span", { className: "muted" }, "не подключено")))),
  );
}
