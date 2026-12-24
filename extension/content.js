// ODM Integration: shows a "Download this video" button over each video
// of the page: the address the <video> plays, and what the background
// script saw this frame load (playlists, the pieces a player fetches).
// Runs in every frame, because players are usually iframes.
(() => {
  if (window.__odmContent) return;
  window.__odmContent = true;

  // Smaller videos are previews (thumbnails that play on hover).
  const MIN_W = 200;
  const MIN_H = 120;
  let items = [];
  // medialist.js runs first in the same content-script world.
  const { fmtSize, menuEntries, anyLive, sitePage, siteName, siteTitle, videoSource, videoItems, numberTitle } = self.odmMediaList;
  // ODM's replies about the streams and site pages (their qualities), by
  // URL; asked once each, again when the reply was a failure that may pass.
  const infos = new Map();
  const asked = new Set();
  // One button per video; a video whose button was closed gets none again.
  const buttons = new Map();
  const dismissed = new WeakSet();

  // The videos shown large enough, each with the address it plays.
  function videos() {
    const out = [];
    for (const v of document.querySelectorAll("video")) {
      if (dismissed.has(v)) continue;
      const r = v.getBoundingClientRect();
      if (r.width < MIN_W || r.height < MIN_H) continue;
      const sources = [...v.querySelectorAll("source")].map((s) => ({ src: s.src, type: s.type }));
      out.push({ el: v, rect: r, area: r.width * r.height, own: videoSource({ currentSrc: v.currentSrc, src: v.src, sources }) });
    }
    return out;
  }

  // The button lives in a closed shadow root so the page's CSS cannot
  // restyle or hide it, and ours cannot leak into the page.
  function build(video) {
    const host = document.createElement("div");
    host.style.cssText = "position:absolute;z-index:2147483647;top:0;left:0;";
    const root = host.attachShadow({ mode: "closed" });
    root.innerHTML = `
      <style>
        .bar { display:flex; gap:2px; font:12px/1.4 system-ui,sans-serif; }
        button { all:unset; cursor:pointer; background:#1f6feb; color:#fff; padding:4px 10px;
                 border-radius:4px; box-shadow:0 1px 4px rgba(0,0,0,.4); white-space:nowrap; }
        button:hover { background:#388bfd; }
        .x { background:#30363d; padding:4px 7px; }
        .menu, .status { font:13px/1.4 system-ui,sans-serif; }
        .menu { margin-top:4px; background:#161b22; color:#e6edf3; border-radius:4px;
                box-shadow:0 2px 8px rgba(0,0,0,.5); min-width:220px; max-height:60vh; overflow-y:auto; }
        .menu div { padding:6px 10px; cursor:pointer; white-space:nowrap; }
        .menu div:hover { background:#1f6feb; }
        .menu .off { color:#8b949e; cursor:default; }
        .menu .off:hover { background:none; }
        .menu .head { color:#8b949e; font-size:11px; padding-bottom:2px; }
        .menu .sub { padding-left:20px; }
        .status { margin-top:4px; background:#161b22; color:#e6edf3; padding:4px 10px; border-radius:4px; }
      </style>
      <div class="bar"><button class="dl"></button><button class="x" title="Hide">✕</button></div>
      <div class="menu" hidden></div>
      <div class="status" hidden></div>`;
    const b = {
      host,
      items: [],
      dl: root.querySelector(".dl"),
      x: root.querySelector(".x"),
      menu: root.querySelector(".menu"),
      status: root.querySelector(".status"),
    };
    b.x.addEventListener("click", (e) => {
      e.stopPropagation();
      dismissed.add(video);
      host.remove();
      buttons.delete(video);
    });
    b.dl.addEventListener("click", (e) => {
      e.stopPropagation();
      // A stream or a site's video opens the menu too, to pick its quality.
      if (b.items.length === 1 && b.items[0].kind === "file") send(b, b.items[0]);
      else toggleMenu(b);
    });
    document.documentElement.appendChild(host);
    return b;
  }

  function toggleMenu(b) {
    if (!b.menu.hidden) {
      b.menu.hidden = true;
      return;
    }
    renderMenu(b);
    b.menu.hidden = false;
  }

  // renderMenu lists the media, each stream with its qualities once ODM
  // has read its playlist, and asks ODM about streams not asked about yet.
  function renderMenu(b) {
    for (const it of b.items) {
      if (it.kind === "file" || it.kind === "live" || asked.has(it.url)) continue;
      asked.add(it.url);
      chrome.runtime.sendMessage({ type: "odm-media-info", item: it }, (reply) => {
        const r = chrome.runtime.lastError || !reply ? { ok: false, error: "ODM is not reachable" } : reply;
        infos.set(it.url, r);
        if (!r.ok && !r.refused) asked.delete(it.url); // ask again next time
        if (!b.menu.hidden) renderMenu(b);
      });
    }
    b.menu.replaceChildren();
    for (const e of menuEntries(b.items, infos)) {
      const row = document.createElement("div");
      row.textContent = e.text;
      if (e.heading) row.className = "head";
      else if (!e.item) row.className = "off";
      if (e.sub) row.classList.add("sub");
      if (e.item) {
        row.addEventListener("click", (ev) => {
          ev.stopPropagation();
          b.menu.hidden = true;
          send(b, e.item);
        });
      }
      b.menu.appendChild(row);
    }
  }

  function flash(b, text) {
    b.status.textContent = text;
    b.status.hidden = false;
    setTimeout(() => (b.status.hidden = true), 3000);
  }

  function send(b, item) {
    // A live stream the player of a site's page reads: yt-dlp can find its
    // new address on the page when this one expires.
    const s = item.kind === "live" && !item.sitePage ? siteItem() : null;
    if (s) item = { ...item, sitePage: s.url };
    if (b.title && !item.title && item.kind !== "site") item = { ...item, title: b.title };
    chrome.runtime.sendMessage({ type: "odm-grab", item }, (reply) => {
      if (chrome.runtime.lastError || !reply) flash(b, "ODM is not reachable");
      else if (!reply.ok) flash(b, `ODM: ${reply.error}`);
      else flash(b, reply.message === "already in the list" ? "Already in ODM" : "Sent to ODM");
    });
  }

  // siteItem is the video of a site's page that yt-dlp downloads (YouTube,
  // TikTok), null elsewhere. A player embedded in another site's page
  // counts too.
  function siteItem() {
    const url = sitePage(location.href);
    if (!url) return null;
    return { kind: "site", site: siteName(url), url, title: siteTitle(document.title) };
  }

  function label(list) {
    if (anyLive(list, infos)) return "● Record live";
    const files = list.filter((i) => i.kind === "file");
    const best = files.sort((a, b) => b.size - a.size)[0];
    if (!best) return "Download this video";
    return `Download this video${best.size ? " · " + fmtSize(best.size) : ""}`;
  }

  // Keeps each button at its video's top-right corner as the page scrolls,
  // resizes or swaps players, and drops the buttons of videos gone.
  let raf = 0;
  function place() {
    raf = 0;
    const vs = videos();
    const lists = videoItems(vs, items, siteItem());
    const shown = new Set();
    let n = 0;
    const count = lists.filter((l) => l.length > 0).length;
    vs.forEach((v, i) => {
      const list = lists[i];
      if (list.length === 0) return;
      n++;
      shown.add(v.el);
      let b = buttons.get(v.el);
      if (!b) {
        b = build(v.el);
        buttons.set(v.el, b);
      }
      const key = list.map((it) => `${it.kind} ${it.url} ${it.size || 0}`).join("\n");
      b.items = list;
      b.title = numberTitle(document.title, n, count);
      if (key !== b.key && !b.menu.hidden) renderMenu(b);
      b.key = key;
      b.dl.textContent = label(list);
      const r = v.rect;
      const w = b.host.getBoundingClientRect().width || 220;
      b.host.style.top = `${window.scrollY + r.top + 8}px`;
      b.host.style.left = `${window.scrollX + Math.max(r.left, r.right - w - 8)}px`;
    });
    for (const [el, b] of buttons) {
      if (shown.has(el)) continue;
      b.host.remove();
      buttons.delete(el);
    }
  }
  const schedule = () => {
    if (!raf) raf = requestAnimationFrame(place);
  };

  function setItems(list) {
    items = Array.isArray(list) ? list : [];
    schedule();
  }

  chrome.runtime.onMessage.addListener((msg) => {
    if (msg && msg.type === "odm-media") setItems(msg.items);
  });
  chrome.runtime.sendMessage({ type: "odm-media-request" }, (list) => {
    if (!chrome.runtime.lastError) setItems(list);
  });

  window.addEventListener("scroll", schedule, { passive: true });
  window.addEventListener("resize", schedule, { passive: true });
  setInterval(schedule, 1000); // players resize or replace the <video> element

  // Alt-click on a link: let the browser download it this once.
  document.addEventListener("click", (e) => {
    if (!e.altKey) return;
    const a = e.target instanceof Element && e.target.closest("a[href]");
    if (a) chrome.runtime.sendMessage({ type: "odm-bypass", url: a.href });
  }, true);
})();
