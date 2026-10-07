"use strict";
// Формы базы (макеты D-Found и D-Access): взять под защиту или сменить
// политику, признать копию самостоятельной, доступ к СУБД. Рисуются поверх
// текущего маршрута; «назад» и сохранение зовут reroute() и возвращают туда,
// откуда форму открыли.

function formScreen({ title, sub, sections, actions, aside }) {
  return el("div", { className: "screen form-screen" },
    el("nav", { className: "crumbs" },
      el("button", { type: "button", className: "back plain", onclick: () => reroute() }, icon("back", 20), "Назад")),
    el("header", { className: "screen-head" }, el("h1", {}, title), sub ? el("span", { className: "meta" }, sub) : ""),
    el("div", { className: `form-grid${aside ? " with-aside" : ""}` },
      el("div", { className: "form-main" }, ...sections, el("div", { className: "side-actions" }, ...actions)),
      aside ? el("div", { className: "form-aside" }, ...[].concat(aside)) : ""),
  );
}

const fittingClassOf = (engine, type) => (type === "FILE" || engine === "NONE" ? "SNAPSHOT"
  : { MSSQL: "PHYSICAL", POSTGRESQL: "LOGICAL" }[engine] || "");

// policyChoices — действующие политики карточками: подходящие базе — первыми
// и выбираемы, неподходящие видны, но выключены (§8.5: сервер их всё равно
// отверг бы с причиной).
function policyChoices(policies, s, destinations, { selected, none } = {}) {
  const fit = fittingClassOf(s?.engine, s?.type);
  const sorted = [...policies].sort((a, b) => (b.method_class === fit) - (a.method_class === fit) || a.name.localeCompare(b.name, "ru"));
  const destName = (id) => destinations.find((x) => x.id === id)?.name || id;
  let value = selected ?? sorted.find((p) => p.method_class === fit)?.id ?? (none ? "" : null);
  const listeners = [];
  const cards = sorted.map((p) => {
    const ok = p.method_class === fit;
    const r = el("input", { type: "radio", name: "policy-choice", value: p.id, checked: p.id === value, disabled: !ok });
    r.onchange = () => { value = p.id; listeners.forEach((fn) => fn()); };
    return el("label", { className: `rcard${ok ? "" : " off"}` }, r, el("span", { className: "rcard-body" },
      el("span", { className: "rcard-title" }, p.name, el("span", { className: "rcard-meta" }, ` · версия ${p.version} · ${p.sources_count} ${plural(p.sources_count, ["база", "базы", "баз"])}`),
        pill(ok ? "подходит" : "не подходит", ok ? "ok" : "neutral")),
      el("span", { className: "rcard-sub" }, ok
        ? `${methodCard(p.method_class)} · ${humanCron(p.cron_schedule, p.timezone)} · ${retentionWords(p)} · ${(p.destinations || []).map(destName).join(", ")}`
        : `Способ «${methodCard(p.method_class)}» не работает с базой ${kindName(s || {})}.`)));
  });
  if (none) {
    const r = el("input", { type: "radio", name: "policy-choice", value: "", checked: value === "" });
    r.onchange = () => { value = ""; listeners.forEach((fn) => fn()); };
    cards.push(el("label", { className: "rcard" }, r, el("span", { className: "rcard-body" },
      el("span", { className: "rcard-title" }, none), el("span", { className: "rcard-sub" }, "Под защиту можно взять позже, как любую базу."))));
  }
  return {
    node: el("div", { className: "rcards" }, ...cards),
    value: () => value,
    policy: () => policies.find((p) => p.id === value) || null,
    onChange: (fn) => listeners.push(fn),
  };
}

// consequence — что произойдёт после назначения политики: когда первая копия,
// каким способом и куда.
function consequence(p, destinations, s) {
  if (!p) return "";
  const next = nextRun(p.cron_schedule, p.timezone);
  const dest = (p.destinations || []).map((id) => destinations.find((x) => x.id === id)?.name || id).join(", ");
  return el("div", { className: "note" }, icon("info", 16, "muted"), el("span", {},
    `Что произойдёт: ${s.name} будет защищаться по «${p.name}». Первая копия по расписанию — `,
    el("b", {}, next ? fmtWhen(next.toISOString()) : humanCron(p.cron_schedule, p.timezone)),
    `, ${methodWords(p.method_class)}, в ${dest || "хранилище политики"}.`));
}

async function protectForm(s) {
  let policies, destinations;
  try {
    [policies, destinations] = await Promise.all([api("/policies"), api("/destinations")]);
    policies = policies.filter((p) => p.active);
  } catch (e) { return handleLoadError(e); }
  if (!policies.length) {
    toast("Сначала заведите политику в разделе «Политики»", true);
    return;
  }
  const changing = !!s.policy_id;
  const choice = policyChoices(policies, s, destinations, { selected: changing ? s.policy_id : undefined });
  const effect = el("div");
  const drawEffect = () => effect.replaceChildren(consequence(choice.policy(), destinations, s) || "");
  choice.onChange(drawEffect);
  drawEffect();
  const now = el("input", { type: "checkbox", checked: !changing });
  const err = el("div", { className: "err" });

  const save = button(changing ? "Сменить политику" : "Взять под защиту", { kind: "primary", onclick: async () => {
    err.textContent = "";
    const p = choice.policy();
    if (!p) { err.textContent = "Выберите подходящую политику."; return; }
    save.disabled = true;
    try {
      const res = await api(`/sources/${s.native_id}/protection`, { method: "PUT", body: { policy_id: p.id, policy_version: p.version } });
      if (now.checked) {
        try { await api(`/sources/${s.native_id}/backup`, { method: "POST" }); } catch { /* скажем ниже */ }
      }
      toast(`${s.name} под защитой по «${p.name}»${res.method ? ` · ${res.method}` : ""}${now.checked ? " · копия поставлена в очередь" : ""}`);
      reroute();
    } catch (e) {
      err.textContent = e.message;
      save.disabled = false;
    }
  } });

  const place = placeOf(s);
  render(formScreen({
    title: changing ? `Сменить политику · ${s.name}` : `Взять под защиту · ${s.name}`,
    sub: `${roleTitle(s.role)} · ${kindTitle(s)} · ${place.db ? `${place.server} → ${place.db}` : place.short}`,
    sections: [
      el("section", { className: "side-panel" },
        panelTitle(changing ? "Новая политика базы" : "Выберите политику",
          `Для базы ${kindName(s)} подходит способ «${methodCard(fittingClassOf(s.engine, s.type))}».`),
        choice.node,
        el("a", { href: "#/policies", className: "link-btn" }, "Создать новую политику…"),
        effect,
        el("label", { className: "check" }, now, "и снять копию сразу"),
        err),
    ],
    actions: [save, button(changing ? "Отмена" : "Пока без защиты", { kind: "ghost-plain", onclick: () => reroute() })],
  }));
}

// adoptForm — признать копию самостоятельной (инв. 12). Политику оператор
// выбирает сам: молча подставить первую попавшуюся значило бы поставить базу
// под чужое расписание и способ. Можно и без политики.
async function adoptForm(item) {
  let policies, sources, destinations;
  try {
    [policies, sources, destinations] = await Promise.all([api("/policies"), api("/sources"), api("/destinations")]);
    policies = policies.filter((p) => p.active);
  } catch (e) { return handleLoadError(e); }
  const s = sources.find((x) => x.native_id === item.SourceID) || { name: item.SourceName, engine: "", type: "" };
  const choice = policyChoices(policies, s, destinations, { none: "Не ставить под защиту сейчас" });
  const err = el("div", { className: "err" });

  const save = button("Признать самостоятельной", { kind: "primary", onclick: async () => {
    err.textContent = "";
    const body = { decision: "ADOPT_AS_FORK" };
    const p = choice.policy();
    if (p) { body.active_policy_id = p.id; body.active_policy_version = p.version; }
    save.disabled = true;
    try {
      const res = await api(`/sources/${item.SourceID}/recognition`, { method: "POST", body });
      toast(res.method ? `${item.SourceName} — самостоятельная база, под защитой` : `${item.SourceName} — самостоятельная база, без защиты`);
      reroute();
    } catch (e) {
      err.textContent = e.message;
      save.disabled = false;
    }
  } });

  render(formScreen({
    title: `Самостоятельная база · ${item.SourceName}`,
    sub: item.Coordinate,
    sections: [
      el("section", { className: "side-panel" },
        panelTitle("Это не копия, а отдельная база",
          `База станет самостоятельной: её копии больше не считаются копиями ${item.LineageName || "оригинала"}. Решение запоминается.`),
        choice.node, err),
    ],
    actions: [save, button("Отмена", { kind: "ghost-plain", onclick: () => reroute() })],
  }));
}

// accessForm — доступ к СУБД (D-Access): учётка бэкапа и, по движку, папка
// для копии или каталог утилит PostgreSQL. Учётку API не показывает — только
// факт, что задана; пароль уходит в секреты под мастер-ключ (мастер §14).
function accessForm(s) {
  const user = el("input", { type: "text", autocomplete: "off", placeholder: s.has_credentials ? "задан — не показывается" : "archikon_backup" });
  const password = el("input", { type: "password", autocomplete: "new-password", placeholder: s.has_credentials ? "оставьте пустым, чтобы не менять" : "" });
  const ms = s.method_settings || {};
  const sqlPath = el("input", { type: "text", placeholder: "E:\\Staging", value: ms.staging?.sql_server_path || "" });
  const localPath = el("input", { type: "text", placeholder: "\\\\srv-sql\\staging", value: ms.staging?.local_path || "" });
  const compression = el("input", { type: "checkbox", checked: !!ms.compression });
  const binDir = el("input", { type: "text", placeholder: "C:\\Program Files\\PostgreSQL\\16\\bin", value: ms.pg_bin_dir || "" });
  const result = el("div", { className: "check-result flush", hidden: true });
  const err = el("div", { className: "err" });
  const place = placeOf(s);
  const pg = s.engine === "POSTGRESQL";

  // persist — сохранить то, что заполнено. Учётку — только если введены и
  // логин, и пароль: правка папки не должна требовать пароль заново.
  const persist = async () => {
    if (user.value.trim() || password.value) {
      if (!user.value.trim() || !password.value) throw new Error("Для учётки нужны и логин, и пароль.");
      await api(`/sources/${s.native_id}/credentials`, { method: "PUT", body: { user: user.value.trim(), password: password.value } });
    }
    const body = {};
    if (pg) {
      if (binDir.value.trim()) body.pg_bin_dir = binDir.value.trim();
    } else {
      if (sqlPath.value.trim() || localPath.value.trim()) body.staging = { sql_server_path: sqlPath.value.trim(), local_path: localPath.value.trim() };
      if (compression.checked) body.compression = true;
    }
    await api(`/sources/${s.native_id}/method-settings`, { method: "PUT", body });
  };

  const save = button("Сохранить", { kind: "primary", onclick: async () => {
    err.textContent = "";
    save.disabled = true;
    try {
      await persist();
      toast("Доступ к СУБД сохранён");
      reroute();
    } catch (e) {
      err.textContent = e.message;
      save.disabled = false;
    }
  } });
  const check = button("Сохранить и проверить", { onclick: async () => {
    err.textContent = "";
    check.disabled = true;
    result.hidden = false;
    result.className = "check-result flush";
    result.textContent = "сохраняю и проверяю подключение…";
    try {
      await persist();
      user.value = password.value = "";
      const r = await api(`/sources/${s.native_id}/check`, { method: "POST" });
      result.className = `check-result flush ${r.ok ? "ok" : "warn"}`;
      result.replaceChildren(icon(r.ok ? "check" : "warning", 16), r.ok ? `подключение есть · ${r.method}` : (r.reasons || []).join("; ") || r.status);
    } catch (e) {
      result.className = "check-result flush danger";
      result.textContent = e.message;
    }
    check.disabled = false;
  } });

  const rights = pg
    ? ["Отдельная роль PostgreSQL, не та, под которой работает 1С: ", el("code", {}, "pg_read_all_data"), " для копии, ", el("code", {}, "CREATEDB"), " — для восстановления новой базой рядом."]
    : ["Отдельный логин SQL Server, не тот, под которым работает 1С: роль ", el("code", {}, "db_backupoperator"), " в базе, для проверки и восстановления новой базой рядом — ", el("code", {}, "dbcreator"), "."];

  render(formScreen({
    title: `Доступ к СУБД · ${s.name}`,
    sub: `${kindName(s)} · ${place.server} → ${place.db}`,
    sections: [
      el("section", { className: "side-panel" },
        panelTitle("Учётка бэкапа", "Пароль хранится зашифрованным и никогда не показывается."),
        el("div", { className: "inline-form-fields" }, labeled("Логин", user), labeled("Пароль", password)),
        el("div", { className: "hint" }, ...rights)),
      pg
        ? el("section", { className: "side-panel" },
            panelTitle("Каталог утилит PostgreSQL", "Где на машине Архикона лежат pg_dump и pg_restore. Пусто — ищутся в PATH."),
            labeled("Каталог bin", binDir),
            el("div", { className: "hint" }, "Версия утилит должна быть не младше сервера — это проверит «Проверить подключение»."))
        : el("section", { className: "side-panel" },
            panelTitle("Куда SQL Server пишет копию", "Если SQL Server на этой же машине, что и Архикон, оставьте пустым: возьмётся каталог бэкапов экземпляра."),
            el("div", { className: "inline-form-fields" },
              labeled(`Как каталог видит SQL Server${place.server ? ` (${place.server})` : ""}`, sqlPath),
              labeled("Как его видит Архикон", localPath)),
            el("label", { className: "check" }, compression, "Сжимать копию средствами SQL Server", el("span", { className: "muted" }, " · меньше, чуть дольше; не в Express"))),
      result, err,
    ],
    actions: [save, check, button("Отмена", { kind: "ghost-plain", onclick: () => reroute() })],
  }));
}

// Прежние имена форм — все ведут на одну страницу доступа.
const credentialsForm = (s) => accessForm(s);
const stagingForm = (s) => accessForm(s);
const pgToolsForm = (s) => accessForm(s);
