"use strict";
// Копии — каталог точек восстановления (макеты M-Catalog и D-Catalog):
// группы по базе, проблемные сверху, в группе — свежие точки и где лежат.
// По умолчанию — только восстанавливаемые: ночью важно, из чего можно
// подняться, а не вся история.

const CopyFilters = { q: "", restorableOnly: true, dest: "" };
const COPIES_PER_GROUP = 3;

async function renderCopies({ soft = false } = {}) {
  if (!soft) render(loading("Копии"));
  let d;
  try {
    const [points, sources, policies, destinations] = await Promise.all([
      api("/catalog"), api("/sources"), api("/policies"), api("/destinations"),
    ]);
    d = { points, sources, policies, destinations };
  } catch (e) {
    return handleLoadError(e);
  }

  const alive = d.points.filter((p) => p.artifact_state === "ALIVE");
  const restorable = alive.filter((p) => p.restorable);
  const bytes = alive.reduce((n, p) => n + p.size_bytes, 0);
  const stores = new Set(alive.map((p) => p.destination_id)).size;
  const meta = [`${alive.length} ${plural(alive.length, ["точка", "точки", "точек"])}`,
    `${restorable.length} ${plural(restorable.length, ["восстанавливаемая", "восстанавливаемых", "восстанавливаемых"])}`,
    `${fmtBytes(bytes)}${stores > 1 ? ` в ${stores} хранилищах` : ""}`];

  const view = el("div", { className: "screen copies" }, screenHead("Копии", meta.join(" · ")));
  if (!d.points.length) {
    view.append(emptyState("Копий пока нет", "Они появятся после первой копии по расписанию или по кнопке «Снять сейчас» на странице базы.", "copies"));
    render(view, { soft });
    return;
  }

  const results = el("div", { className: "copy-groups" });
  const fill = () => results.replaceChildren(...copyGroups(d));
  view.append(copiesToolbar(d, fill), results);
  if (d.points.length >= 200) {
    view.append(el("div", { className: "list-foot" }, "Показаны 200 последних точек; вся история базы — на её странице."));
  }
  fill();
  render(view, { soft });
  scheduleRefresh(false);
}

function copiesToolbar(d, fill) {
  const input = el("input", { type: "search", placeholder: "База", value: CopyFilters.q });
  input.addEventListener("input", () => { CopyFilters.q = input.value; fill(); });
  const only = el("input", { type: "checkbox", checked: CopyFilters.restorableOnly });
  only.addEventListener("change", () => { CopyFilters.restorableOnly = only.checked; fill(); });

  const used = d.destinations.filter((x) => d.points.some((p) => p.destination_id === x.id));
  const chips = el("div", { className: "chips" });
  const drawChips = () => {
    const chip = (label, key) => el("button", {
      type: "button", className: `chip${CopyFilters.dest === key ? " on" : ""}`,
      onclick: () => { CopyFilters.dest = key; drawChips(); fill(); },
    }, label);
    chips.replaceChildren(chip("Все хранилища", ""),
      ...used.map((x) => chip(`${x.plugin_type === "local" ? "Папка" : "S3"} ${x.name}`, x.id)));
  };
  drawChips();

  return el("div", { className: "toolbar" },
    el("label", { className: "search" }, icon("search", 18, "muted"), el("span", { className: "sr-only" }, "Поиск по имени базы"), input),
    el("label", { className: "check" }, only, "только восстанавливаемые"),
    used.length > 1 ? chips : "",
    el("span", { className: "sort-hint desk-only" }, "Группы по базе · новые сверху"),
  );
}

function copyGroups(d) {
  const q = CopyFilters.q.trim().toLowerCase();
  const byBase = new Map();
  for (const p of d.points) {
    if (CopyFilters.restorableOnly && !p.restorable) continue;
    if (CopyFilters.dest && p.destination_id !== CopyFilters.dest) continue;
    if (q && !(p.source_name || "").toLowerCase().includes(q)) continue;
    if (!byBase.has(p.source_ref)) byBase.set(p.source_ref, []);
    byBase.get(p.source_ref).push(p);
  }
  if (!byBase.size) {
    return [emptyState("Ничего не нашлось", CopyFilters.restorableOnly
      ? "Восстанавливаемых копий под этот фильтр нет. Снимите галочку, чтобы увидеть непроверенные."
      : "Копий под этот фильтр нет.", "search")];
  }

  const sourceOf = (id) => d.sources.find((s) => s.native_id === id);
  const groups = [...byBase.entries()].map(([id, points]) => {
    const s = sourceOf(id);
    return { id, s, st: s ? baseState(s) : null, points: points.sort((a, b) => new Date(b.created_at) - new Date(a.created_at)) };
  });
  groups.sort((a, b) => (a.st?.rank ?? 7) - (b.st?.rank ?? 7)
    || (a.s?.name || a.points[0].source_name || "").localeCompare(b.s?.name || b.points[0].source_name || "", "ru"));
  return groups.map((g) => copyGroup(g, d));
}

function copyGroup({ id, s, st, points }, d) {
  const name = s?.name || points[0].source_name || id;
  const policy = s ? policyOf(d.policies, s) : null;
  const all = d.points.filter((p) => p.source_ref === id && p.artifact_state === "ALIVE");
  const meta = [s ? kindTitle(s) : "", policy?.name,
    `${all.length} ${plural(all.length, ["точка", "точки", "точек"])}`,
    fmtBytes(all.reduce((n, p) => n + p.size_bytes, 0))].filter(Boolean).join(" · ");
  const newest = points.find((p) => p.restorable);
  const shown = points.slice(0, COPIES_PER_GROUP);
  const rest = points.length - shown.length;

  const head = el("div", { className: "group-head" },
    el("div", { className: "group-title" },
      s ? el("a", { href: routeHash("base", id) }, name) : el("span", {}, name),
      st ? pill(st.running ? "Идёт копия" : st.word, st.running ? "neutral" : st.tone) : pill("снята с учёта", "neutral")),
    el("div", { className: "group-meta" }, meta),
    newest && canOperate() ? el("div", { className: "group-action desk-only" },
      button("Восстановить из последней", { kind: "soft", size: "md", onclick: () => restoreDialog(newest, s) })) : "",
  );

  const more = rest > 0 ? (s
    ? el("a", { className: "list-more", href: routeHash("base", id) }, `Ещё ${rest} ${plural(rest, ["точка", "точки", "точек"])} ${name}`)
    : el("span", { className: "list-foot" }, `и ещё ${rest}`)) : "";

  return el("section", { className: "copy-group" }, head,
    el("div", { className: "list phone-only" }, ...shown.map((p) => {
      const ps = pointState(p);
      const sub = [ps.word, whereStored(p), p.keep_until ? `до ${fmtDay(p.keep_until)}` : "", keepKind(p)].filter(Boolean).join(" · ");
      return el("div", { className: "item" },
        dot(ps.tone, true),
        el("span", { className: "grow" },
          el("span", { className: "item-title" }, `${fmtShort(p.created_at)} · ${fmtBytes(p.size_bytes)}`),
          el("span", { className: `item-sub ${ps.tone === "ok" ? "" : ps.tone + "-text"}`.trim() }, sub)),
        copyAction(p, s, "sm"));
    })),
    el("div", { className: "table-wrap desk-only" }, el("table", { className: "table" },
      el("thead", {}, el("tr", {}, ...["Снята", "Способ", "Размер", "Проверка", "Хранилище", "Хранится до", ""].map((h, i) =>
        el("th", { className: i === 2 ? "num" : i === 6 ? "act" : "" }, h)))),
      el("tbody", {}, ...shown.map((p) => {
        const ps = pointState(p);
        return rowLink(el("tr", {},
          el("td", {}, fmtShort(p.created_at)),
          el("td", {}, methodShort(p.class)),
          el("td", { className: "num" }, fmtBytes(p.size_bytes)),
          el("td", {}, statusText(ps.word, ps.tone)),
          el("td", { className: "muted" }, whereStored(p)),
          el("td", { className: "muted" }, [p.keep_until ? fmtDay(p.keep_until) : "", keepKind(p)].filter(Boolean).join(" · ") || "—"),
          el("td", { className: "act" }, copyAction(p, s, "sm"))), routeHash("base", p.source_ref));
      })))),
    more,
  );
}

function copyAction(p, s, size) {
  if (!canOperate()) return "";
  if (p.restorable) return button("Восстановить", { kind: "soft", size, onclick: () => restoreDialog(p, s) });
  if (p.artifact_state === "ALIVE") {
    return button(pointState(p).failed ? "Проверить снова" : "Проверить", { kind: "outline", size, onclick: () => verifyNow(p) });
  }
  return "";
}

// verifyNow — «проверить сейчас» (v1.9): пробное восстановление в очередь.
async function verifyNow(p) {
  try {
    await api(`/points/${p.id}/verify`, { method: "POST" });
    toast("Проверка поставлена в очередь — итог появится в списке копий");
  } catch (e) {
    toast(e.message, true);
  }
}
