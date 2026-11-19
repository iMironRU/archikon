"use strict";
// Восстановление базы (макеты M-Restore и M-RestoreResult): шторка с выбором
// «рядом» или «поверх» и ценой до кнопки, затем экран хода и итога
// #/restore/<id>. Само восстановление идёт на сервере в фоне (v1.12): с
// экрана можно уйти, ход виден на обзоре.

// restoreDialog — шторка восстановления из точки p. Базу s подтянем сами,
// если вызывающий её не знает (старый каталог).
async function restoreDialog(p, s) {
  if (!s) {
    try {
      s = (await api("/sources")).find((x) => x.native_id === p.source_ref);
    } catch (e) { return toast(e.message, true); }
    if (!s) return toast("База этой копии больше не известна", true);
  }
  const file = s.type === "FILE";
  const place = placeOf(s);
  const stamp = new Date();
  const ymd = `${stamp.getFullYear()}${String(stamp.getMonth() + 1).padStart(2, "0")}${String(stamp.getDate()).padStart(2, "0")}`;
  const suffix = `_restored_${ymd}_${String(stamp.getHours()).padStart(2, "0")}${String(stamp.getMinutes()).padStart(2, "0")}`;
  // Ключ идемпотентности — на шторку: двойное нажатие не заведёт два восстановления.
  const idempotencyKey = uuid();
  const lost = s.status === "LOST";

  let mode = "safe";
  const newName = el("input", { type: "text", value: file ? place.path + suffix : (place.db || s.name) + suffix, autocomplete: "off" });
  const typed = el("input", { type: "text", placeholder: s.name, autocomplete: "off" });
  const err = el("div", { className: "err" });

  const option = (key, { title, badge, text, field, fieldLabel, danger }) => {
    const radio = el("input", { type: "radio", name: "restore-mode", checked: key === mode });
    const card = el("label", { className: `choice${danger ? " danger" : ""}` },
      radio,
      el("span", { className: "choice-body" },
        el("span", { className: "choice-title" }, title, badge ? pill(badge, "ok") : ""),
        el("span", { className: "choice-text" }, text),
        el("span", { className: "choice-field" }, el("span", { className: "choice-label" }, fieldLabel), field)));
    radio.addEventListener("change", () => { mode = key; sync(); });
    field.addEventListener("focus", () => { if (mode !== key) { radio.checked = true; mode = key; sync(); } });
    return card;
  };

  const safe = option("safe", {
    title: "Новой базой рядом", badge: "безопасно",
    text: `Текущая ${s.name} останется как есть. Появится самостоятельная копия — её можно подключить в 1С.`,
    fieldLabel: file ? "Каталог новой базы" : `Имя новой базы на ${place.server}`,
    field: newName,
  });
  const over = option("over", {
    title: lost ? `На прежнее место ${s.name}` : `Поверх существующей ${s.name}`, danger: true,
    text: [lost ? "Сервер сейчас не видит базу; если она там всё же есть, она будет " : "База на месте будет ",
      el("b", {}, "затёрта"), ". Если там чужая база, её копии осиротеют. Отменить нельзя. Будет поднят governance-алерт."],
    fieldLabel: "Введите имя базы, чтобы подтвердить",
    field: typed,
  });

  const go_ = button("", { kind: "primary", size: "big" });
  const sync = () => {
    safe.classList.toggle("on", mode === "safe");
    over.classList.toggle("on", mode === "over");
    if (mode === "safe") {
      go_.className = "btn primary big";
      go_.textContent = "Восстановить новой базой рядом";
      go_.disabled = !newName.value.trim();
    } else {
      go_.className = "btn danger big";
      go_.textContent = `Затереть ${s.name} и восстановить`;
      go_.disabled = typed.value.trim() !== s.name;
    }
  };
  newName.addEventListener("input", sync);
  typed.addEventListener("input", sync);

  const ps = pointState(p);
  const body = el("div", { className: "sheet" },
    el("span", { className: "sheet-grip phone-only" }),
    el("header", { className: "sheet-head" },
      el("div", { className: "sheet-title-row" },
        el("h2", { className: "sheet-title" }, `Восстановить ${s.name}`),
        el("button", { type: "button", className: "icon-btn", ariaLabel: "Закрыть", onclick: () => close() }, icon("close", 20))),
      el("div", { className: "sheet-sub" }, dot(ps.tone),
        `из копии ${fmtShort(p.created_at)} · ${fmtBytes(p.size_bytes)} · ${ps.tone === "ok" ? "проверена" : ps.word}`)),
    el("div", { className: "sheet-scroll" },
      // Снимок тома снимается без остановки 1С (v1.40): об этом надо сказать
      // ДО восстановления, а не удивляться «тестированию и исправлению» после.
      p.snapshot_note ? el("div", { className: "note warn-note" }, icon("warning", 16, "warn"),
        el("span", {}, p.snapshot_note)) : "",
      el("h3", { className: "overline" }, "Куда восстановить"),
      safe, over,
      el("div", { className: "note" }, icon("info", 16, "muted"),
        "Восстановление идёт без ограничения скорости. Можно уйти с экрана — ход будет виден на обзоре."),
      err),
    el("footer", { className: "sheet-foot" },
      go_,
      el("button", { type: "button", className: "btn ghost-plain", onclick: () => close() }, "Отмена")),
  );

  go_.onclick = async () => {
    err.textContent = "";
    const target = mode === "safe" ? newName.value.trim() : (file ? s.coordinate : place.db || s.name);
    if (mode === "safe" && target.toLowerCase() === (file ? s.coordinate : place.db).toLowerCase()) {
      err.textContent = "Это имя прежней базы. Чтобы восстановить на её место, выберите «поверх».";
      return;
    }
    go_.disabled = true;
    try {
      const res = await api("/restores", {
        method: "POST",
        body: {
          point_id: p.id,
          // Координату цели нормализует сервер (инв. 11): у файловой — каталог,
          // у клиент-серверной — тот же сервер СУБД, что у источника.
          target_database: target,
          replacement_mode: mode === "safe" ? "SAFE_NEW_INSTANCE" : "DESTRUCTIVE_OVERWRITE",
          idempotency_key: idempotencyKey,
        },
      });
      close();
      go("restore", res.restore_id);
    } catch (e) {
      err.textContent = e.status === 412 ? "Копия не проверена — восстанавливаться из неё нельзя." : e.message;
      go_.disabled = false;
    }
  };

  sync();
  const close = openDialog(body, { tone: "sheet-dialog", label: `Восстановить ${s.name}` });
}

// ── Ход и итог ────────────────────────────────────────────────────────────

const RESTORE_TYPES = {
  ROLLBACK: "база возвращена к состоянию копии", RENAME: "база восстановлена под новым адресом",
  FORK: "новая база рядом, самостоятельная копия", OVERWRITE: "чужая база на месте затёрта копией",
};

async function renderRestore(id, { soft = false } = {}) {
  if (!soft) render(loading());
  let r, point = null;
  try {
    r = await api(`/restores/${encodeURIComponent(id)}`);
    if (r.source_id) {
      const points = await api(`/catalog?source_id=${encodeURIComponent(r.source_id)}`);
      point = points.find((p) => p.id === r.point_id) || null;
    }
  } catch (e) {
    if (e.status === 404) {
      return render(el("div", { className: "screen" },
        emptyState("Восстановление не найдено", "Ссылка устарела или восстановления с таким номером не было.", "restore")));
    }
    return handleLoadError(e);
  }

  const name = r.source_name || "база";
  const where = r.target_database || r.target_coordinate;
  const view = el("div", { className: "screen restore-page" },
    el("nav", { className: "crumbs" },
      el("a", { href: r.source_id ? routeHash("base", r.source_id) : "#/bases", className: "back" }, icon("back", 20), name)),
  );

  if (r.status === "RUNNING") {
    view.append(restoreRunning(r, point, where));
  } else if (r.status === "SUCCESS") {
    view.append(...restoreDone(r, point, name, where));
  } else {
    view.append(restoreFailed(r, point, name));
  }
  render(view, { soft });
  if (r.status === "RUNNING") scheduleRefresh(true, 2000);
}

function restoreRunning(r, point, where) {
  const pr = r.progress;
  const started = new Date(r.started_at);
  const phase = pr?.phase;
  // Шаги — только те, что сервер действительно делает: прочитать копию и
  // развернуть её. «Проверки, что база открывается» нет — не рисуем.
  const steps = [
    ["fetch", "Копия прочитана из хранилища и расшифрована"],
    ["apply", "СУБД разворачивает базу"],
  ];
  const at = phase === "apply" || phase === "restore" ? 1 : 0;
  const sub = [
    pr?.total_bytes ? `${fmtBytes(pr.done_bytes)} из ${fmtBytes(pr.total_bytes)}` : pr?.done_bytes ? fmtBytes(pr.done_bytes) : "",
    pr?.speed_bps ? fmtSpeed(pr.speed_bps) : "скорость без ограничения",
    pr?.eta_seconds >= 1 ? `осталось около ${fmtDuration(pr.eta_seconds * 1000)}` : "",
  ].filter(Boolean).join(" · ");

  return el("section", { className: "result running" },
    el("div", { className: "result-head" },
      el("span", { className: "result-badge warn" }, icon("clock", 22)),
      el("div", {},
        el("h1", {}, "Идёт восстановление"),
        el("div", { className: "result-sub" }, `начато в ${hhmm(started)} · прошло ${fmtDuration(Date.now() - started) }`))),
    el("div", { className: "result-progress" },
      el("div", { className: "result-line" },
        el("span", {}, `${point ? `Копия ${hhmm(new Date(point.created_at))}` : "Копия"} → ${where}`),
        el("span", { className: "result-pct" }, pr?.percent != null ? `${pr.percent}%` : "")),
      el("div", { className: "bar tall" }, el("div", { className: "fill warn", style: `width:${pr?.percent ?? 0}%` })),
      el("div", { className: "result-sub" }, sub)),
    el("ol", { className: "steps" }, ...steps.map(([, text], i) =>
      el("li", { className: i < at ? "done" : i === at ? "now" : "" },
        i < at ? icon("check", 16, "ok") : el("span", { className: "step-ring" }), text))),
    el("div", { className: "result-note" }, "Можно уйти с экрана: восстановление идёт на сервере, ход виден на обзоре."),
  );
}

function restoreDone(r, point, name, where) {
  const took = r.finished_at ? fmtDuration(new Date(r.finished_at) - new Date(r.started_at)) : "";
  const destructive = r.replacement_mode === "DESTRUCTIVE_OVERWRITE";
  const fork = r.recognized_type === "FORK";
  const out = [el("section", { className: "result ok" },
    el("div", { className: "result-head" },
      el("span", { className: "result-badge ok" }, icon("check", 24)),
      el("div", {},
        el("h1", {}, "База восстановлена"),
        el("div", { className: "result-sub" }, [hhmm(new Date(r.started_at)),
          r.finished_at ? ` → ${hhmm(new Date(r.finished_at))}` : "", took ? ` · ${took}` : ""].join("")))),
    kv(
      ["Что", RESTORE_TYPES[r.recognized_type] || r.recognized_type || "восстановлено"],
      ["Откуда", point ? `копия ${name} от ${fmtShort(point.created_at)}` : `копия ${name}`],
      ["Куда", el("span", { className: "mono" }, where)],
    ),
    el("div", { className: "result-text" }, fork
      ? `Подключите её в 1С как новую базу. Прежняя ${name} не тронута.`
      : destructive ? "База на месте заменена копией." : `База ${name} возвращена к состоянию копии.`),
    r.error ? el("div", { className: "result-sub" }, r.error) : "",
  )];

  if (fork || destructive) {
    out.push(el("section", { className: "qcard" },
      el("div", { className: "q-body" },
        el("div", { className: "q-label" }, "Поднят governance-алерт"),
        el("div", { className: "q-text small" }, destructive
          ? `База ${name} затёрта восстановлением. Ответственный за ПДн увидит это в алертах, скрыть нельзя.`
          : `Копия данных ${name} появилась в новом месте. Ответственный за ПДн увидит это в алертах, скрыть нельзя.`))));
  }
  if (fork) {
    out.push(el("section", { className: "panel pad" },
      el("div", { className: "panel-title" }, "Что дальше с новой базой"),
      el("div", { className: "panel-text flush" },
        "Сканер найдёт её при следующем проходе и спросит, самостоятельная ли это база. Если она временная, ответьте «Это копия» — защищать её не будем.")));
  }
  out.push(el("div", { className: "result-actions" },
    r.source_id ? button(`К базе ${name}`, { kind: "primary", size: "big", onclick: () => go("base", r.source_id) }) : "",
    (fork || destructive) ? el("a", { className: "btn ghost-plain", href: "#/alerts" }, "Открыть алерты") : ""));
  return out;
}

function restoreFailed(r, point, name) {
  return el("section", { className: "result danger" },
    el("div", { className: "result-head" },
      el("span", { className: "result-badge danger" }, icon("error", 24)),
      el("div", {},
        el("h1", {}, "Восстановить не удалось"),
        el("div", { className: "result-sub" }, `начато ${fmtShort(r.started_at)}`))),
    el("div", { className: "result-text" }, r.error || "Сервер не сообщил причину."),
    el("div", { className: "result-actions" },
      point && canOperate() ? button("Попробовать снова", { kind: "primary", size: "big", onclick: () => restoreDialog(point) }) : "",
      r.source_id ? button(`К базе ${name}`, { onclick: () => go("base", r.source_id) }) : ""),
  );
}
