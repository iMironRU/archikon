"use strict";
// Задачи — история запусков копий (v1.38): что шло, когда, чем кончилось.
//
// Зачем отдельный экран: утром нужен ответ «что было ночью и что упало», а до
// этого история жила только внутри карточки базы — по двадцать строк и по
// одной базе. Здесь — всё сразу, с фильтрами по периоду, статусу и базе.

const TaskFilters = { days: 7, status: "", q: "" };
const TASKS_LIMIT = 300;

async function renderTasks({ soft = false } = {}) {
  if (!soft) render(loading("Задачи"));
  let tasks;
  try {
    tasks = await api(`/tasks?limit=${TASKS_LIMIT}`);
  } catch (e) {
    return handleLoadError(e);
  }

  // Считаем по всем загруженным задачам, а не по отфильтрованным: подписи
  // чипов должны оставаться на месте, иначе фильтр «упавшие · 3» исчезнет,
  // как только его включат.
  const dayMs = 24 * 3600 * 1000;
  const since = (n) => Date.now() - n * dayMs;
  const inWindow = tasks.filter((t) => TaskFilters.days === 0
    || new Date(t.started_at).getTime() >= since(TaskFilters.days));
  const countOf = (status) => inWindow.filter((t) => t.status === status).length;

  const shown = inWindow
    .filter((t) => !TaskFilters.status || t.status === TaskFilters.status)
    .filter((t) => !TaskFilters.q
      || t.source_name.toLowerCase().includes(TaskFilters.q.toLowerCase()));

  const failed = countOf("FAILED");
  const meta = [
    `${shown.length} ${plural(shown.length, ["задача", "задачи", "задач"])}`,
    failed ? `${failed} ${plural(failed, ["упала", "упали", "упали"])}` : "падений нет",
    TaskFilters.days ? `за ${TaskFilters.days} ${plural(TaskFilters.days, ["день", "дня", "дней"])}` : "за всё время",
  ];

  const view = el("div", { className: "screen tasks" }, screenHead("Задачи", meta.join(" · ")));
  if (!tasks.length) {
    view.append(emptyState("Задач ещё не было",
      "Задачи появляются, когда срабатывает расписание или когда копию снимают вручную.", "overview"));
    render(view, { soft });
    return;
  }

  const body = el("div");
  const fill = () => body.replaceChildren(tasksTable(shown));
  view.append(tasksToolbar(tasks, countOf, fill), body,
    el("div", { className: "list-foot" },
      `Показаны ${Math.min(tasks.length, TASKS_LIMIT)} последних задач. Вся история одной базы — в её карточке.`));
  fill();
  render(view, { soft });
  // Идущие задачи меняют процент — обновляемся, пока они есть.
  scheduleRefresh(tasks.some((t) => t.status === "RUNNING"));
}

function tasksToolbar(tasks, countOf, fill) {
  const periods = [[1, "сутки"], [7, "неделя"], [30, "месяц"], [0, "всё время"]];
  const periodChips = el("div", { className: "chips" }, ...periods.map(([days, label]) =>
    el("button", {
      type: "button", className: `chip${TaskFilters.days === days ? " on" : ""}`,
      onclick: () => { TaskFilters.days = days; reroute({ soft: true }); },
    }, label)));

  const statuses = [["", "все"], ["FAILED", "упавшие"], ["SUCCESS", "успешные"], ["RUNNING", "идут"]];
  const statusChips = el("div", { className: "chips" }, ...statuses.map(([key, label]) => {
    const n = key ? countOf(key) : 0;
    return el("button", {
      type: "button", className: `chip${TaskFilters.status === key ? " on" : ""}`,
      onclick: () => { TaskFilters.status = key; reroute({ soft: true }); },
    }, label, key && n ? el("span", { className: "muted" }, " · ", String(n)) : "");
  }));

  const input = el("input", { type: "search", placeholder: "База", value: TaskFilters.q });
  input.addEventListener("input", () => { TaskFilters.q = input.value; fill(); });

  return el("div", { className: "toolbar" },
    el("div", { className: "toolbar-row" }, periodChips),
    el("div", { className: "toolbar-row" }, statusChips, el("div", { className: "toolbar-end" }, input)));
}

// tasksTable — таблица на десктопе, карточки на телефоне (стили .phone-only).
function tasksTable(tasks) {
  if (!tasks.length) {
    return el("div", { className: "list" }, el("div", { className: "item muted" }, "Под эти условия задач нет."));
  }
  const row = (t) => {
    const dur = t.ended_at ? fmtDuration(new Date(t.ended_at) - new Date(t.started_at))
      : (t.progress?.percent != null ? `${t.progress.percent}%` : "идёт");
    return el("tr", {},
      el("td", {}, fmtShort(t.started_at)),
      el("td", { className: "cell-wrap" },
        el("a", { className: "cell-name", href: routeHash("base", t.source_id) }, t.source_name || t.source_id)),
      el("td", {}, statusText(taskWord(t.status), taskTone(t.status))),
      el("td", {}, dur),
      el("td", {}, t.size_bytes ? fmtBytes(t.size_bytes) : el("span", { className: "muted" }, "—")),
      el("td", {}, el("span", { className: "muted" }, t.started_by === "schedule" ? "по расписанию" : "вручную")),
      el("td", { className: "cell-wrap" }, t.error ? el("span", { className: "danger-text" }, shortError(t.error)) : ""),
    );
  };
  return el("div", {},
    el("table", { className: "table desk-only" },
      el("thead", {}, el("tr", {},
        el("th", {}, "Когда"), el("th", {}, "База"), el("th", {}, "Статус"),
        el("th", {}, "Длительность"), el("th", {}, "Размер"), el("th", {}, "Запуск"), el("th", {}, "Причина"))),
      el("tbody", {}, ...tasks.map(row))),
    el("div", { className: "list phone-only" }, ...tasks.map((t) => el("div", { className: "item" },
      el("div", { className: "item-head" },
        el("a", { className: "cell-name", href: routeHash("base", t.source_id) }, t.source_name || t.source_id),
        statusText(taskWord(t.status), taskTone(t.status))),
      el("div", { className: "muted" }, fmtShort(t.started_at), " · ",
        t.ended_at ? fmtDuration(new Date(t.ended_at) - new Date(t.started_at)) : "идёт",
        t.size_bytes ? ` · ${fmtBytes(t.size_bytes)}` : ""),
      t.error ? el("div", { className: "danger-text" }, shortError(t.error)) : ""))));
}

function taskWord(status) {
  return { SUCCESS: "снята", FAILED: "упала", RUNNING: "идёт", QUEUED: "в очереди", CANCELED: "отменена" }[status] || status;
}

function taskTone(status) {
  return { SUCCESS: "ok", FAILED: "danger", RUNNING: "warn", QUEUED: "muted", CANCELED: "muted" }[status] || "";
}

function shortError(text) {
  const line = String(text).split("\n").filter((x) => x.trim()).pop() || "";
  return line.length > 160 ? line.slice(0, 157) + "…" : line;
}

function fmtDuration(ms) {
  if (!isFinite(ms) || ms < 0) return "—";
  // Отказ до первой секунды — это не «0 с», а «сразу»: так и пишем, иначе
  // выглядит как сбой отображения.
  if (ms < 1000) return "сразу";
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s} с`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m} мин`;
  const h = Math.floor(m / 60);
  return `${h} ч ${m % 60} мин`;
}
