"use strict";
// Экраны до входа (макеты M-Login, M-Unlock, Recovery): вход по токену,
// разблокировка после перезапуска (LOCKED, §13.3) и мастер восстановления
// чистого экземпляра из самобэкапа (RECOVERY, §12.3, §13.4) — папка или S3.
// Меню на них нет: setChrome(false).

const host = () => location.host;

// passwordField — поле с кнопкой «показать».
function passwordField(input, label) {
  const eye = el("button", { type: "button", className: "eye", ariaLabel: `Показать ${label}` }, icon("eye", 20));
  eye.onclick = () => { input.type = input.type === "password" ? "text" : "password"; input.focus(); };
  return el("span", { className: "pw-field" }, input, eye);
}

function gateField(label, control, hint) {
  return el("label", { className: "gate-field" }, el("span", { className: "gate-label" }, label), control,
    hint ? el("span", { className: "gate-hint" }, hint) : "");
}

function gateHero({ tone = "", iconName = "shield", title, text, status }) {
  return el("div", { className: "gate-hero" },
    el("span", { className: `gate-mark ${tone}`.trim() }, icon(iconName, 36)),
    el("div", { className: "gate-titles" }, el("h1", {}, title), text ? el("p", {}, text) : ""),
    status || "");
}

const lostServerNote = () => el("div", { className: "gate-foot" },
  el("span", {}, "Сервер потерян? Поставьте Архикон на новую машину: чистый экземпляр сам откроет мастер восстановления из самобэкапа."));

// renderGate — что показать без входа: разблокировку или вход по токену.
function renderGate() {
  setChrome(false);
  if (App.mode === "NORMAL") return renderTokenGate();
  return renderUnlock();
}

// renderTokenGate — вход в работающий инстанс: только токен доступа.
function renderTokenGate() {
  const token = el("input", { type: "password", placeholder: "выдаёт оператор Архикона", autocomplete: "off", autofocus: true });
  const err = el("div", { className: "gate-error", hidden: true });
  const submit = button("Войти", { kind: "primary", size: "big" });
  const go_ = async (e) => {
    e?.preventDefault();
    err.hidden = true;
    const value = token.value.trim();
    if (!value) { err.hidden = false; err.textContent = "Введите токен."; return; }
    submit.disabled = true;
    App.token = value;
    try {
      // Проверяем токен сразу: неверный не должен запоминаться в браузере.
      await api("/me");
      localStorage.setItem("archikon_token", value);
      boot();
    } catch (ex) {
      App.token = "";
      submit.disabled = false;
      if (ex.status === 0) return renderOffline();
      err.hidden = false;
      err.textContent = ex.status === 401
        ? "Токен не подошёл. Проверьте, не отозван ли он, и попросите новый у оператора."
        : ex.message;
    }
  };
  submit.onclick = go_;
  const form = el("form", { className: "gate-form", onsubmit: go_ },
    gateField("Токен доступа", passwordField(token, "токен"), "Запомнится в этом браузере, второй раз спрашивать не будем."),
    err, submit);
  render(el("div", { className: "gate" },
    gateHero({ title: "Архикон", text: `${host()} · копии баз 1С`,
      status: el("span", { className: "summary ok" }, dot("ok"), "Сервер работает") }),
    form,
    el("div", { className: "gate-foot" }, el("span", {}, "Токен даёт роль «оператор» или «наблюдатель». Пароля у Архикона нет.")),
    lostServerNote()));
}

// renderOffline — сервер не отвечает: что проверить, и кнопка повторить.
function renderOffline() {
  setChrome(false);
  render(el("div", { className: "gate" },
    gateHero({ title: "Архикон", text: `${host()} · копии баз 1С`,
      status: el("span", { className: "summary danger" }, dot("danger"), "Сервер не отвечает") }),
    el("section", { className: "gate-card" },
      el("div", { className: "gate-card-title" }, "Не удалось связаться с Архиконом"),
      el("div", { className: "gate-card-text" }, `Адрес ${host()} не отвечает. Возможно, сервер перезагружается или вы вне локальной сети. Копии по расписанию это не останавливает.`),
      el("ul", { className: "gate-list" },
        el("li", {}, "Проверьте VPN или Wi-Fi офиса."),
        el("li", {}, "Если сервер только что перезапустили, подождите минуту."),
        el("li", {}, "Если сервер потерян, Архикон поднимается из самобэкапа на новой машине.")),
      button("Повторить", { kind: "primary", size: "big", onclick: boot }))));
}

// gateError — прежнее имя: инстанс недоступен.
const gateError = () => (renderOffline(), el("div"));

// renderUnlock — LOCKED: служба перезапустилась, ключи закрыты (§13.3).
function renderUnlock() {
  const pass = el("input", { type: "password", autocomplete: "current-password", autofocus: true });
  const token = el("input", { type: "password", value: App.token, autocomplete: "off", placeholder: "выдаёт оператор Архикона" });
  const err = el("div", { className: "gate-error", hidden: true });
  // Без этого флажка перезагрузка сервера = ночь без копий: служба встаёт в
  // LOCKED и планировщик не работает, пока человек не введёт фразу. Поэтому
  // флажок включён по умолчанию, а рядом сказано, что именно происходит.
  const autoUnlock = el("input", { type: "checkbox", checked: true, id: "gate-auto-unlock" });
  const submit = button("Разблокировать", { kind: "primary", size: "big" });
  const go_ = async (e) => {
    e?.preventDefault();
    err.hidden = true;
    if (!pass.value) { err.hidden = false; err.textContent = "Введите фразу."; return; }
    // Разблокировка меняет состояние инстанса — сервер пускает к ней только
    // с токеном оператора (§12.4).
    if (!token.value.trim()) { err.hidden = false; err.textContent = "Введите токен оператора: разблокирует только оператор."; return; }
    submit.disabled = true;
    App.token = token.value.trim();
    localStorage.setItem("archikon_token", App.token);
    try {
      await api("/auth/unlock", { method: "POST", body: { passphrase: pass.value } });
      // Авторазблокировка — отдельным запросом: если она не удалась, разблокировка
      // всё равно состоялась, и молча терять это нельзя, но и мешать входу незачем.
      try {
        await api("/settings/auto-unlock", { method: "PUT", body: { enabled: autoUnlock.checked, passphrase: pass.value } });
      } catch (e) {
        console.warn("авторазблокировка не настроена:", e.message);
      }
      pass.value = "";
      boot();
    } catch (ex) {
      submit.disabled = false;
      if (ex.status === 0) return renderOffline();
      err.hidden = false;
      // На неверную фразу — один текст, как и на сервере, чтобы не помогать
      // подбору; отказ по токену сервер называет отдельно.
      err.textContent = ex.status === 403 ? "Разблокировать может только оператор: этот токен — наблюдателя."
        : ex.status === 401 && /токен/.test(ex.message) ? "Токен не подошёл: нужен действующий токен оператора."
        : ex.status === 401 ? "Не удалось разблокировать. Проверьте фразу." : ex.message;
    }
  };
  submit.onclick = go_;
  render(el("div", { className: "gate" },
    gateHero({ tone: "warn", iconName: "lock", title: "Архикон заблокирован",
      text: ["Служба перезапустилась, и ключи шифрования закрыты. Это обычный режим, не авария. Пока вы не введёте фразу, копии ", el("b", {}, "не снимаются"), "."],
      status: el("span", { className: "summary warn" }, dot("warn"), `Защита на паузе · ${host()}`) }),
    el("form", { className: "gate-form", onsubmit: go_ },
      gateField("Passphrase", passwordField(pass, "фразу"), "Фраза, которой открываются ключи шифрования копий."),
      gateField("Токен оператора", passwordField(token, "токен"), App.token ? "запомнен в этом браузере" : "разблокирует только оператор; токен запомнится в этом браузере"),
      el("label", { className: "gate-check", for: "gate-auto-unlock" },
        autoUnlock,
        el("span", {}, "Разблокировать автоматически при следующих перезапусках")),
      el("div", { className: "gate-hint" }, "Фраза запечатывается средствами Windows для учётной записи службы: после перезагрузки копии продолжатся сами. Без этого они стоят, пока кто-нибудь не введёт фразу вручную."),
      err, submit),
    el("div", { className: "gate-foot" }, el("span", {}, "Забыли фразу? Её нельзя восстановить — можно только сменить, если вы вошли раньше.")),
    lostServerNote()));
}

// ── Чистый экземпляр: новый или восстановить (§12.2, v1.17) ──────────────

// renderRecovery — первый экран чистого экземпляра: завести новый (фраза и
// первый токен оператора задаются здесь, нигде не хранятся) или поднять
// прежний из самобэкапа.
function renderRecovery() {
  setChrome(false);
  const choice = (iconName, title, text, onclick) => el("button", { type: "button", className: "choice-card", onclick },
    el("span", { className: "gate-mark small" }, icon(iconName, 24)),
    el("span", { className: "choice-card-body" }, el("span", { className: "choice-card-title" }, title), el("span", { className: "choice-card-text" }, text)),
    icon("chevronRight", 20, "muted"));
  render(el("div", { className: "wizard" },
    el("header", { className: "wizard-head" },
      el("h1", {}, "Архикон установлен"),
      el("p", {}, "Это чистый экземпляр: политик, ключей и копий в нём нет. С чего начнём?")),
    el("div", { className: "choice-cards" },
      choice("shield", "Новый экземпляр", "Первая установка: задать фразу шифрования копий и получить токен оператора.", renderNewInstance),
      choice("restore", "Восстановить из самобэкапа", "Сервер потерян, а самобэкап Архикона остался в папке или в S3.", renderRecoveryWizard)),
    el("div", { className: "wizard-foot" }, `Чистый экземпляр · ${host()} · кто первым завершит настройку, тот и станет оператором`)));
}

// renderNewInstance — фраза и первый токен оператора (v1.17).
function renderNewInstance() {
  setChrome(false);
  const pass = el("input", { type: "password", autocomplete: "new-password", placeholder: "не короче 12 символов", autofocus: true });
  const repeat = el("input", { type: "password", autocomplete: "new-password", placeholder: "повторите" });
  const tokenName = el("input", { type: "text", value: "первый вход", maxLength: 64 });
  const autoUnlock = el("input", { type: "checkbox", checked: true, id: "wizard-auto-unlock" });
  const err = el("div", { className: "gate-error", hidden: true });
  const create = button("Создать экземпляр", { kind: "primary" });
  const fail = (text) => { err.hidden = false; err.textContent = text; };

  create.onclick = async () => {
    err.hidden = true;
    if ([...pass.value].length < 12) return fail("Фраза — не короче 12 символов.");
    if (pass.value !== repeat.value) return fail("Повтор не совпадает.");
    create.disabled = true;
    try {
      const res = await api("/recovery/initialize", { method: "POST", body: { passphrase: pass.value, token_name: tokenName.value.trim() } });
      // Новый экземпляр — единственный момент, когда фраза есть на руках: если
      // не запечатать её сейчас, первый же перезапуск остановит копии.
      if (autoUnlock.checked) {
        try {
          App.token = res.token;
          await api("/settings/auto-unlock", { method: "PUT", body: { enabled: true, passphrase: pass.value } });
        } catch (e) {
          console.warn("авторазблокировка не настроена:", e.message);
        }
      }
      pass.value = repeat.value = "";
      showFirstToken(res);
    } catch (e) {
      create.disabled = false;
      fail(e.status === 409 ? "Экземпляр уже заведён — обновите страницу." : e.message);
    }
  };

  render(el("div", { className: "wizard" },
    el("header", { className: "wizard-head" },
      el("button", { type: "button", className: "back plain", onclick: renderRecovery }, icon("back", 18), "Назад"),
      el("h1", {}, "Новый экземпляр"),
      el("p", {}, "Задайте фразу шифрования. Ею открываются ключи всех копий этого Архикона.")),
    el("section", { className: "wizard-card" },
      el("div", { className: "two" }, gateField("Passphrase", passwordField(pass, "фразу")), gateField("Ещё раз", passwordField(repeat, "фразу"))),
      el("ol", { className: "numbered" },
        el("li", {}, "Фразу ", el("b", {}, "нельзя восстановить"), ": потеряете её — копии не расшифровать. Запишите в менеджер паролей."),
        el("li", {}, "После перезапуска сервера Архикон закрывает ключи и просит фразу заново — до этого копии не снимаются. Галочка ниже убирает этот простой: фраза запечатывается средствами Windows для службы."),
        el("li", {}, "Вместе с экземпляром выпускается токен оператора: им входят в интерфейс и разблокируют Архикон.")),
      gateField("Имя токена", tokenName, "по нему токен узнают в списке, например «ноутбук админа»"),
      el("label", { className: "gate-check", for: "wizard-auto-unlock" },
        autoUnlock,
        el("span", {}, "Разблокировать автоматически после перезапуска сервера")),
      err,
      el("div", { className: "side-actions" }, create))));
}

// showFirstToken — токен показывается один раз; войти — после «сохранил».
function showFirstToken(res) {
  const code = el("code", { className: "token-value big" }, res.token);
  const saved = el("input", { type: "checkbox" });
  const enter = button("Войти в Архикон", { kind: "primary", disabled: true, onclick: () => {
    App.token = res.token;
    localStorage.setItem("archikon_token", res.token);
    boot();
  } });
  saved.onchange = () => { enter.disabled = !saved.checked; };
  render(el("div", { className: "wizard" },
    el("header", { className: "wizard-head" },
      el("h1", {}, "Экземпляр создан"),
      el("p", {}, "Ключи заведены, Архикон работает. Осталось сохранить токен оператора.")),
    el("section", { className: "wizard-card" },
      el("div", { className: "form-label" }, `Токен «${res.token_name}» · оператор`),
      code,
      el("div", { className: "side-actions" },
        button("Скопировать", { onclick: async () => {
          try { await navigator.clipboard.writeText(res.token); toast("Скопировано"); }
          catch {
            const range = document.createRange(); range.selectNodeContents(code);
            getSelection().removeAllRanges(); getSelection().addRange(range);
            toast("Выделено — скопируйте вручную");
          }
        } })),
      el("div", { className: "warn-note" }, "Токен показывается один раз. Он нужен, чтобы войти с другого браузера и чтобы разблокировать Архикон после перезапуска сервера. Сохраните его рядом с фразой."),
      el("label", { className: "check" }, saved, "Я сохранил токен и фразу"),
      el("div", { className: "side-actions" }, enter))));
}

// ── Мастер восстановления экземпляра из самобэкапа (§12.3, §13.4) ────────

const RECOVERY_STEPS = ["Хранилище", "Самобэкап", "Passphrase", "Перезапуск"];

function renderRecoveryWizard() {
  setChrome(false);
  const st = { step: 1, kind: "s3", backups: [], pick: null };
  // Поля живут между шагами: «Назад» не должен стирать введённое.
  const f = {
    path: el("input", { type: "text", placeholder: "E:\\ArchikonBackups" }),
    endpoint: el("input", { type: "text", placeholder: "https://s3.example.ru" }),
    bucket: el("input", { type: "text", placeholder: "backups" }),
    prefix: el("input", { type: "text", value: "archikon" }),
    region: el("input", { type: "text", placeholder: "пусто — спросить у хранилища" }),
    keyId: el("input", { type: "text", autocomplete: "off", placeholder: "ключ доступа" }),
    secret: el("input", { type: "password", autocomplete: "off", placeholder: "секретный ключ" }),
    pass: el("input", { type: "password", autocomplete: "off", placeholder: "фраза с прежнего сервера" }),
    // SFTP, FTP, Яндекс Диск (v1.20).
    host: el("input", { type: "text", placeholder: "backup.example.ru" }),
    port: el("input", { type: "number", min: "1", max: "65535", placeholder: "по умолчанию" }),
    rpath: el("input", { type: "text", value: "/backups/archikon" }),
    user: el("input", { type: "text", autocomplete: "off" }),
    password: el("input", { type: "password", autocomplete: "off" }),
    sshKey: el("textarea", { rows: 3, className: "mono-input", placeholder: "закрытый ключ, если входили ключом" }),
    hostKey: el("input", { type: "text", className: "mono-input", placeholder: "SHA256:… — пусто: запомнить при подключении" }),
    tls: el("select", {}, el("option", { value: "explicit" }, "FTPS (AUTH TLS)"), el("option", { value: "implicit" }, "FTPS, порт 990"), el("option", { value: "" }, "без шифрования")),
    diskPath: el("input", { type: "text", value: "disk:/Архикон" }),
    token: el("input", { type: "password", autocomplete: "off", placeholder: "OAuth-токен Яндекс Диска" }),
  };
  // drBody — запрос bootstrap для выбранного вида хранилища; ошибка — строкой.
  const drBody = () => {
    const v = (x) => x.value.trim();
    const port = Number(f.port.value) > 0 ? { port: Number(f.port.value) } : {};
    switch (st.kind) {
      case "local":
        return v(f.path) ? { plugin_type: "local", endpoint: { path: v(f.path) }, credentials: {} } : "Укажите путь.";
      case "s3":
        if (!v(f.endpoint) || !v(f.bucket)) return "Нужны адрес и бакет.";
        return {
          plugin_type: "s3",
          endpoint: Object.fromEntries(Object.entries({ endpoint: v(f.endpoint), bucket: v(f.bucket), prefix: v(f.prefix), region: v(f.region) }).filter(([, x]) => x)),
          credentials: { access_key_id: v(f.keyId), secret_access_key: f.secret.value },
        };
      case "sftp": {
        if (!v(f.host) || !v(f.rpath) || !v(f.user)) return "Нужны сервер, каталог и пользователь.";
        const creds = { user: v(f.user) };
        if (f.password.value) creds.password = f.password.value;
        if (v(f.sshKey)) creds.private_key = v(f.sshKey);
        const endpoint = { host: v(f.host), path: v(f.rpath), ...port };
        if (v(f.hostKey)) endpoint.host_key = v(f.hostKey);
        return { plugin_type: "sftp", endpoint, credentials: creds };
      }
      case "ftp": {
        if (!v(f.host) || !v(f.rpath) || !v(f.user)) return "Нужны сервер, каталог и пользователь.";
        const endpoint = { host: v(f.host), path: v(f.rpath), ...port };
        if (f.tls.value) endpoint.tls = f.tls.value;
        return { plugin_type: "ftp", endpoint, credentials: { user: v(f.user), password: f.password.value } };
      }
      case "yandex_disk":
        if (!v(f.diskPath) || !v(f.token)) return "Нужны папка и токен.";
        return { plugin_type: "yandex_disk", endpoint: { path: v(f.diskPath) }, credentials: { token: v(f.token) } };
    }
    return "Выберите хранилище.";
  };

  const draw = () => {
    const bar = el("ol", { className: "wizard-steps" }, ...RECOVERY_STEPS.map((name, i) =>
      el("li", { className: i + 1 < st.step ? "done" : i + 1 === st.step ? "now" : "" },
        i + 1 < st.step ? icon("check", 14) : el("span", { className: "step-n" }, String(i + 1)), name)));
    const body = [null, step1, step2, step3, step4][st.step]();
    render(el("div", { className: "wizard" },
      el("header", { className: "wizard-head" },
        el("button", { type: "button", className: "back plain", onclick: renderRecovery }, icon("back", 18), "Назад"),
        el("h1", {}, "Восстановление Архикона"),
        el("p", {}, "Это чистый экземпляр: политик, ключей и списка копий в нём нет. Поднимем их из самобэкапа в хранилище. Четыре шага, каждый объяснён.")),
      bar, body,
      el("div", { className: "wizard-foot" }, "Чистый экземпляр · режим RECOVERY · API отвечает только на запросы восстановления")));
  };

  const step1 = () => {
    const err = el("div", { className: "gate-error", hidden: true });
    const kind = (k, title, sub) => {
      const r = el("input", { type: "radio", name: "dr-kind", checked: st.kind === k });
      r.onchange = () => { st.kind = k; draw(); };
      return el("label", { className: "rcard" }, r, el("span", { className: "rcard-body" },
        el("span", { className: "rcard-title" }, title), el("span", { className: "rcard-sub" }, sub)));
    };
    const server = [el("div", { className: "two" }, gateField("Сервер", f.host), gateField("Порт", f.port)),
      gateField("Каталог на сервере", f.rpath),
      el("div", { className: "two" }, gateField("Пользователь", f.user), gateField("Пароль", passwordField(f.password, "пароль")))];
    const fields = {
      local: [gateField("Путь", f.path, "Как его видит эта машина: диск или сетевая папка.")],
      s3: [el("div", { className: "two" }, gateField("Адрес", f.endpoint), gateField("Бакет", f.bucket)),
        el("div", { className: "two" }, gateField("Префикс", f.prefix), gateField("Регион", f.region)),
        el("div", { className: "two" }, gateField("Ключ доступа", f.keyId), gateField("Секретный ключ", passwordField(f.secret, "ключ")))],
      sftp: [...server, gateField("Закрытый ключ", f.sshKey), gateField("Отпечаток ключа сервера", f.hostKey,
        "Пусто — Архикон запомнит ключ при подключении и покажет его: сверьте с администратором.")],
      ftp: [...server, gateField("Шифрование", f.tls)],
      yandex_disk: [gateField("Папка на Диске", f.diskPath), gateField("OAuth-токен", passwordField(f.token, "токен"))],
    }[st.kind] || [];
    const find = button("Найти самобэкапы", { kind: "primary" });
    find.onclick = async () => {
      err.hidden = true;
      const body = drBody();
      if (typeof body === "string") { err.hidden = false; err.textContent = body; return; }
      find.disabled = true;
      try {
        const res = await api("/recovery/bootstrap", { method: "POST", body });
        st.hostKey = res.host_key || "";
        st.backups = (res.backups || []).sort((a, b) => new Date(b.CreatedAt) - new Date(a.CreatedAt));
        st.pick = st.backups[0]?.Key || null;
        st.step = 2;
        draw();
      } catch (e) {
        find.disabled = false;
        err.hidden = false;
        err.textContent = `${e.message}. Проверьте данные и повторите.`;
      }
    };
    return el("section", { className: "wizard-card" },
      el("h2", {}, "Где лежит самобэкап"),
      el("p", { className: "muted-2" }, "Доступ вводится вручную: сохранённых настроек у чистого экземпляра нет, и расшифровать их пока нечем."),
      el("div", { className: "rcards two-col" },
        kind("local", "Папка", "локальный диск или сетевая папка"), kind("s3", "S3", "адрес, бакет и ключи доступа"),
        kind("sftp", "SFTP", "сервер по SSH"), kind("ftp", "FTP", "FTP или FTPS"),
        kind("yandex_disk", "Яндекс Диск", "папка и OAuth-токен")),
      ...fields,
      st.kind !== "local" ? el("div", { className: "hint" }, "Доступ нужен только чтобы прочитать самобэкап. После восстановления Архикон возьмёт сохранённые настройки хранилища из него.") : "",
      err,
      el("div", { className: "side-actions" }, find));
  };

  const shortFP = (fp) => (fp && fp.length > 10 ? `${fp.slice(0, 4)}…${fp.slice(-4)}` : fp || "—");

  const step2 = () => {
    if (!st.backups.length) {
      return el("section", { className: "wizard-card" },
        el("h2", {}, "Самобэкапов не нашлось"),
        el("p", { className: "muted-2" }, "В этом хранилище нет самобэкапов Архикона. Проверьте путь или префикс — возможно, самобэкап лежит в другом месте."),
        el("div", { className: "side-actions" }, button("Назад", { onclick: () => { st.step = 1; draw(); } })));
    }
    const newestFP = st.backups[0].MasterFP;
    const shown = st.backups.slice(0, 8);
    const rows = shown.map((b, i) => {
      const r = el("input", { type: "radio", name: "dr-backup", checked: st.pick === b.Key });
      r.onchange = () => { st.pick = b.Key; };
      const other = b.MasterFP && newestFP && b.MasterFP !== newestFP;
      return el("label", { className: "rcard" }, r, el("span", { className: "rcard-body" },
        el("span", { className: "rcard-title" }, fmtShort(b.CreatedAt), i === 0 ? pill("рекомендуем", "ok") : ""),
        el("span", { className: "rcard-sub" }, [fmtBytes(b.SizeBytes), `ключ ${shortFP(b.MasterFP)}`, i === 0 ? "самый свежий" : "",
          other ? "другой мастер-ключ, чем у самого свежего" : ""].filter(Boolean).join(" · "))));
    });
    return el("section", { className: "wizard-card" },
      el("h2", {}, `Найдено ${st.backups.length} ${plural(st.backups.length, ["самобэкап", "самобэкапа", "самобэкапов"])}`),
      el("p", { className: "muted-2" }, "Обычно нужен самый свежий. Старый пригодится, если фраза с тех пор менялась."),
      st.hostKey ? el("div", { className: "note" }, icon("key", 16, "muted"), el("span", {}, "Ключ SFTP-сервера: ", el("code", {}, st.hostKey), " — сверьте с администратором сервера.")) : "",
      el("div", { className: "rcards" }, ...rows),
      st.backups.length > shown.length ? el("div", { className: "hint" }, `… и ещё ${st.backups.length - shown.length}, с ${fmtDay(st.backups[st.backups.length - 1].CreatedAt)}`) : "",
      el("div", { className: "side-actions" },
        button("Дальше", { kind: "primary", onclick: () => { if (st.pick) { st.step = 3; draw(); } } }),
        button("Назад", { kind: "ghost-plain", onclick: () => { st.step = 1; draw(); } })));
  };

  const step3 = () => {
    const b = st.backups.find((x) => x.Key === st.pick);
    const err = el("div", { className: "gate-error", hidden: true });
    const restore = button("Восстановить состояние", { kind: "primary" });
    restore.onclick = async () => {
      err.hidden = true;
      if (!f.pass.value) { err.hidden = false; err.textContent = "Введите фразу."; return; }
      restore.disabled = true;
      try {
        await api("/recovery/restore", { method: "POST", body: { key: st.pick, passphrase: f.pass.value } });
        f.pass.value = "";
        st.step = 4;
        draw();
      } catch (e) {
        restore.disabled = false;
        err.hidden = false;
        err.textContent = e.status === 401
          ? "Не удалось расшифровать. Если фразу меняли после этого самобэкапа, вернитесь и выберите более ранний."
          : e.message;
      }
    };
    return el("section", { className: "wizard-card" },
      el("h2", {}, "Passphrase"),
      el("p", { className: "muted-2" }, `Фраза, которой открывались ключи на прежнем сервере. Самобэкап от ${b ? fmtShort(b.CreatedAt) : "—"} зашифрован ключом ${shortFP(b?.MasterFP)}.`),
      gateField("Passphrase", passwordField(f.pass, "фразу"), "На любую неудачу ответ один: «не удалось расшифровать»."),
      err,
      el("div", { className: "side-actions" }, restore,
        button("Назад", { kind: "ghost-plain", onclick: () => { st.step = 2; draw(); } })));
  };

  const step4 = () => {
    const b = st.backups.find((x) => x.Key === st.pick);
    return el("section", { className: "wizard-card" },
      el("div", { className: "result-head" }, el("span", { className: "result-badge ok" }, icon("check", 22)),
        el("div", {}, el("h2", {}, "Состояние восстановлено"), el("div", { className: "result-sub" }, b ? `из самобэкапа от ${fmtShort(b.CreatedAt)}` : ""))),
      el("div", { className: "form-label" }, "Что дальше"),
      el("ol", { className: "numbered" },
        el("li", {}, "Архикон перезапустится сам через несколько секунд и попросит фразу — ту же, что на прежнем сервере."),
        el("li", {}, "Войти можно токеном с прежнего сервера: токены восстановлены вместе с состоянием."),
        el("li", {}, "Источники сканера задаются у службы (установщик, параметры сканера) — проверьте, что они как на прежнем сервере.")),
      el("div", { className: "note" }, icon("info", 16, "muted"),
        "Базы 1С на новом сервере могут лежать по другим адресам. После первого скана Архикон спросит про каждую, которая не нашлась на прежнем месте."),
      el("div", { className: "side-actions" },
        button("Продолжить", { kind: "primary", onclick: boot }),
        button("Начать заново", { kind: "ghost-plain", onclick: () => { st.step = 1; draw(); } })));
  };

  draw();
}
