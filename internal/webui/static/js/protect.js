"use strict";
// Массовый приём под защиту (v1.34).
//
// Зачем отдельный экран: у клиента сорок четыре базы, и брать их по одной —
// это сорок четыре формы с одной и той же политикой и одной и той же учёткой.
// Здесь: выбрать пачкой, один раз указать политику и учётку СУБД, получить
// отчёт «принята / почему нет» по каждой базе.
//
// Экран намеренно не трогает список «Базы»: там своя логика фильтров и
// самообновления, а приём — разовая операция, которая заканчивается отчётом.

async function renderProtectBatch({ soft = false } = {}) {
  if (!soft) render(loading("Взять базы под защиту"));
  let d;
  try {
    const [sources, policies, destinations] = await Promise.all([
      api("/sources"), api("/policies"), api("/destinations"),
    ]);
    d = { sources, policies: policies.filter((p) => p.active), destinations };
  } catch (e) {
    return handleLoadError(e);
  }

  const candidates = d.sources.filter((s) => canProtect(s));
  if (!candidates.length) {
    render(el("div", { className: "screen" }, screenHead("Принять базы под защиту"),
      emptyState("Принимать нечего",
        "Все найденные базы уже под защитой — или ждут решения о природе в разделе «Базы».", "check")));
    return;
  }

  const selected = new Set();
  const rows = new Map();
  const err = el("div", { className: "err" });
  const report = el("div", { className: "list" });

  const counter = el("span", { className: "muted" }, "");

  const toggle = (s, box) => {
    if (box.checked) selected.add(s.native_id);
    else selected.delete(s.native_id);
    updateCounter();
  };
  const updateCounter = () => {
    counter.textContent = `выбрано ${selected.size} из ${candidates.length}`;
    save.disabled = selected.size === 0;
  };

  const list = el("div", { className: "list" }, ...candidates.map((s) => {
    const box = el("input", { type: "checkbox" });
    box.addEventListener("change", () => toggle(s, box));
    rows.set(s.native_id, box);
    const db = s.db;
    const where = db?.resolved
      ? `${db.observed && db.observed !== db.resolved ? `${db.observed} → ` : ""}${db.resolved}`
      : s.coordinate;
    return el("label", { className: "item scan-row" }, box,
      el("span", { className: "grow" },
        el("span", { className: "item-title wrap" }, s.name),
        el("span", { className: "item-sub" }, [kindTitle(s), where].filter(Boolean).join(" · ")),
        s.has_credentials || !needsDBCreds(s) ? "" : el("span", { className: "item-sub warn-text" },
          "учётка СУБД не задана — задайте ниже одну на всю пачку")),
      dot(s.status === "LOST" ? "danger" : "ok", true));
  }));

  const allBox = el("input", { type: "checkbox" });
  allBox.addEventListener("change", () => {
    for (const [id, box] of rows) {
      box.checked = allBox.checked;
      if (allBox.checked) selected.add(id); else selected.delete(id);
    }
    updateCounter();
  });

  // Политика одна на пачку: класс метода должен подходить движку каждой базы,
  // иначе сервер откажет по конкретной базе — и это честно.
  const policiesNode = el("select", {}, ...d.policies.map((p) => el("option", { value: `${p.id}@${p.version}` },
    `${p.name} · ${methodCard(p.method_class)} · ${retentionWords(p)}`)));
  if (!d.policies.length) {
    render(el("div", { className: "screen" }, screenHead("Принять базы под защиту"),
      emptyState("Нет политик", "Сначала заведите политику в разделе «Политики».", "policies")));
    return;
  }

  const user = el("input", { type: "text", className: "mono-input", placeholder: "archikon_backup", autocomplete: "off" });
  const password = el("input", { type: "password", className: "mono-input", autocomplete: "new-password" });
  const doBackup = el("input", { type: "checkbox" });

  const save = button("Взять под защиту", { kind: "primary", onclick: async () => {
    err.textContent = "";
    save.disabled = true;
    const [policyId, version] = policiesNode.value.split("@");
    const body = {
      source_ids: [...selected],
      policy_id: policyId,
      policy_version: Number(version),
    };
    if (user.value.trim()) body.credentials = { user: user.value.trim(), password: password.value };

    try {
      const res = await api("/sources/protect", { method: "POST", body });
      const failed = (res.results || []).filter((r) => !r.ok);
      report.replaceChildren(...(res.results || []).map((r) => el("div",
        { className: "item" },
        dot(r.ok ? "ok" : "danger", true),
        el("span", { className: "grow" },
          el("span", { className: "item-title wrap" }, r.name || r.source_id),
          r.ok
            ? el("span", { className: "item-sub" }, r.method || "под защитой")
            : el("span", { className: "item-sub warn-text" }, r.error)))));

      if (doBackup.checked) {
        const ok = (res.results || []).filter((r) => r.ok);
        for (const r of ok) {
          try { await api(`/sources/${r.source_id}/backup`, { method: "POST" }); } catch { /* покажем итог ниже */ }
        }
      }
      toast(failed.length
        ? `Принято ${res.protected}, отказов ${res.failed} — причины в списке`
        : `Принято ${res.protected} ${plural(res.protected, ["база", "базы", "баз"])}`, failed.length > 0);
      // Принятые уходят из выбора: остаётся то, что требует внимания.
      for (const r of res.results || []) {
        if (r.ok) {
          selected.delete(r.source_id);
          const box = rows.get(r.source_id);
          if (box) box.disabled = true;
        }
      }
      updateCounter();
    } catch (e) {
      err.textContent = e.message;
    }
    save.disabled = selected.size === 0;
  } });

  updateCounter();

  render(formScreen({
    title: "Принять базы под защиту",
    sub: "Одна политика и одна учётка на пачку; отчёт — по каждой базе",
    sections: [
  el("section", { className: "side-panel" },
    panelTitle("Кого принимаем", counter.textContent),
    el("label", { className: "check" }, allBox, "выбрать все"),
    list),
  el("section", { className: "side-panel" },
    panelTitle("Как защищаем"),
    labeled("Политика", policiesNode, el("div", { className: "hint" },
      "Класс метода должен подходить движку базы: файловым — снимок тома, SQL-базе — копия средствами СУБД. Если не подходит, сервер откажет по этой базе и скажет причину.")),
    labeled("Учётка СУБД (необязательно)", el("div", {},
      user, password,
      el("div", { className: "hint" },
        "Одна на всю пачку — обычный случай: один логин бэкапа на сервер. Файловым базам она не нужна и не сохраняется. ",
        "Пароль уходит в секреты под мастер-ключ инстанса и в журнал не попадает."))),
    el("label", { className: "check" }, doBackup, "снять копии сразу после приёма"),
    err),
  report,
    ],
    actions: [save, button("К базам", { kind: "ghost-plain", onclick: () => go("bases") })],
  }));
}

// needsDBCreds — методу нужна учётка СУБД (у снимка тома её нет).
function needsDBCreds(s) {
  return s.type === "CLIENT_SERVER";
}
