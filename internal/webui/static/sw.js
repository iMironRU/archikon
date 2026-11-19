// Service worker: делает PWA устанавливаемым и держит оболочку офлайн.
//
// Кэшируем только статику оболочки. Данные (/api/*) НЕ кэшируем: показывать
// вчерашний каталог как сегодняшний опаснее, чем честно не открыться — это
// решения о восстановлении, а не лента новостей.
const SHELL = "archikon-shell-v16";
const ASSETS = [
  "/", "/tokens.css", "/styles.css",
  "/js/core.js", "/js/overview.js", "/js/bases.js", "/js/base.js", "/js/restore.js", "/js/copies.js", "/js/tasks.js", "/js/alerts.js", "/js/policies.js", "/js/settings.js", "/js/forms.js", "/js/protect.js", "/js/gates.js",
  "/js/shell.js",
  "/icon.svg", "/manifest.webmanifest",
];

self.addEventListener("install", (e) => {
  e.waitUntil(caches.open(SHELL).then((c) => c.addAll(ASSETS)).then(() => self.skipWaiting()));
});

self.addEventListener("activate", (e) => {
  e.waitUntil(
    caches.keys().then((keys) =>
      Promise.all(keys.filter((k) => k !== SHELL).map((k) => caches.delete(k)))
    ).then(() => self.clients.claim())
  );
});

self.addEventListener("fetch", (e) => {
  const url = new URL(e.request.url);
  // API всегда из сети: состояние должно быть настоящим.
  if (url.pathname.startsWith("/api/")) return;
  // Оболочка — из сети с откатом в кэш, чтобы обновления подхватывались.
  e.respondWith(fetch(e.request).catch(() => caches.match(e.request).then((r) => r || caches.match("/"))));
});
