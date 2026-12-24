const test = require("node:test");
const assert = require("node:assert/strict");
const ml = require("../medialist.js");

test("orderMedia puts streams first, oldest first, then files by size", () => {
  const got = ml.orderMedia([
    { url: "f1", kind: "file", size: 10 },
    { url: "s2", kind: "stream", at: 20 },
    { url: "f2", kind: "file", size: 99 },
    { url: "s1", kind: "stream", at: 10 },
  ]).map((x) => x.url);
  assert.deepEqual(got, ["s1", "s2", "f2", "f1"]);
});

test("mediaLabel", () => {
  assert.equal(ml.mediaLabel({ kind: "stream", format: "HLS" }), "HLS stream");
  assert.equal(ml.mediaLabel({ kind: "stream" }), "Media stream");
  assert.equal(ml.mediaLabel({ kind: "file", mime: "video/mp4", size: 1536 }), "mp4 file, 1.50 KB");
  assert.equal(ml.mediaLabel({ kind: "file", size: 0 }), "video file");
});

test("ago", () => {
  assert.equal(ml.ago(0, 5000), "");
  assert.equal(ml.ago(1000, 13000), "12s ago");
  assert.equal(ml.ago(0 + 1, 1 + 180000), "3 min ago");
  assert.equal(ml.ago(1, 1 + 7200000), "2 h ago");
});

test("menuEntries lists a stream's qualities once ODM has read it", () => {
  const master = { url: "https://cdn/master.m3u8", kind: "stream", format: "HLS", at: 1 };
  const variant = { url: "https://cdn/720.m3u8", kind: "stream", format: "HLS", at: 2 };
  const file = { url: "https://cdn/a.mp4", kind: "file", mime: "video/mp4", size: 2048, at: 3 };
  const items = [file, variant, master];

  // Nothing read yet: each stream waits, files can be sent at once.
  let got = ml.menuEntries(items, new Map());
  assert.deepEqual(got.map((e) => [e.text, !!e.item]), [
    ["HLS stream · reading qualities…", false],
    ["HLS stream · reading qualities…", false],
    ["mp4 file, 2.00 KB", true],
  ]);

  const infos = new Map([
    [master.url, { ok: true, stream: { kind: "hls", note: "Live stream: ODM records it.", qualities: [
      { label: "1080p · 4.5 Mbps · H.264", estimate: 3 * 1024 * 1024 },
      { label: "720p · 2.0 Mbps · H.264" },
    ] } }],
    [variant.url, { ok: true, stream: { kind: "hls", single: true, qualities: [{ label: "As found (one quality)" }] } }],
  ]);
  got = ml.menuEntries(items, infos);
  assert.deepEqual(got.map((e) => e.text), [
    "HLS stream",
    "1080p · 4.5 Mbps · H.264 · ~3.00 MB",
    "720p · 2.0 Mbps · H.264",
    "Live stream: ODM records it.",
    "mp4 file, 2.00 KB", // the one-quality playlist is left out
  ]);
  assert.ok(got[0].heading && !got[0].item);
  assert.equal(got[1].item.quality, "1080p · 4.5 Mbps · H.264");
  assert.equal(got[1].item.url, master.url);
  assert.ok(!got[3].item);
});

test("menuEntries: one quality alone, refused, or not read", () => {
  const s = { url: "https://cdn/v.m3u8", kind: "stream", format: "HLS" };
  const one = new Map([[s.url, { ok: true, stream: { kind: "hls", single: true, qualities: [{ label: "As found (one quality)", estimate: 1024 }] } }]]);
  assert.deepEqual(ml.menuEntries([s], one).map((e) => [e.text, !!e.item]), [["HLS stream · one quality · ~1.00 KB", true]]);
  const drm = new Map([[s.url, { ok: false, refused: true, error: "this stream is DRM-protected and cannot be downloaded" }]]);
  assert.deepEqual(ml.menuEntries([s], drm).map((e) => [e.text, !!e.item]),
    [["HLS stream · this stream is DRM-protected and cannot be downloaded", false]]);
  const down = new Map([[s.url, { ok: false, error: "ODM is not running" }]]);
  const e = ml.menuEntries([s], down);
  assert.equal(e[0].text, "HLS stream · best quality");
  assert.equal(e[0].item.quality, undefined);
});

test("sitePage gives YouTube videos one watch address", () => {
  const watch = "https://www.youtube.com/watch?v=jNQXAC9IVRw";
  for (const href of [
    "https://www.youtube.com/watch?v=jNQXAC9IVRw&list=PL1&t=4s",
    "https://m.youtube.com/watch?v=jNQXAC9IVRw",
    "https://youtu.be/jNQXAC9IVRw?si=x",
    "https://www.youtube.com/shorts/jNQXAC9IVRw",
    "https://www.youtube.com/embed/jNQXAC9IVRw?autoplay=1",
    "https://www.youtube-nocookie.com/embed/jNQXAC9IVRw",
    "https://www.youtube.com/live/jNQXAC9IVRw",
  ]) {
    assert.equal(ml.sitePage(href), watch, href);
  }
  assert.equal(ml.sitePage("https://music.youtube.com/watch?v=jNQXAC9IVRw"), "https://music.youtube.com/watch?v=jNQXAC9IVRw");
  for (const href of ["https://www.youtube.com/", "https://www.youtube.com/@channel", "https://www.youtube.com/watch?v=short",
    "https://example.com/watch?v=jNQXAC9IVRw", "not a url"]) {
    assert.equal(ml.sitePage(href), "", href);
  }
});

test("sitePage gives TikTok videos and live pages", () => {
  const cases = {
    "https://www.tiktok.com/@some.one/live?enter_from_merge=others_homepage": "https://www.tiktok.com/@some.one/live",
    "https://m.tiktok.com/@some_one/video/7301234567890123456?lang=en": "https://www.tiktok.com/@some_one/video/7301234567890123456",
    "https://www.tiktok.com/": "",
    "https://www.tiktok.com/foryou": "",
    "https://www.tiktok.com/@someone": "",
    "https://www.tiktok.com/@someone/video/abc": "",
    "https://www.tiktok.com/@someone/live/extra": "",
  };
  for (const [href, want] of Object.entries(cases)) assert.equal(ml.sitePage(href), want, href);
  assert.equal(ml.siteName("https://www.tiktok.com/@someone/live"), "TikTok");
  assert.equal(ml.siteName("https://www.youtube.com/watch?v=jNQXAC9IVRw"), "YouTube");
});

test("siteTitle drops the site's name", () => {
  assert.equal(ml.siteTitle("(3) Me at the zoo - YouTube"), "Me at the zoo");
  assert.equal(ml.siteTitle("A song - YouTube Music"), "A song");
  assert.equal(ml.siteTitle("someone is LIVE | TikTok"), "someone is LIVE");
  assert.equal(ml.siteTitle("Plain"), "Plain");
  // Only the site's own title: nothing, so ODM asks yt-dlp.
  assert.equal(ml.siteTitle("TikTok - Make Your Day"), "");
  assert.equal(ml.siteTitle("(2) TikTok - Make Your Day"), "");
  assert.equal(ml.siteTitle("TikTok"), "");
  assert.equal(ml.siteTitle("YouTube"), "");
  assert.equal(ml.siteTitle("TikTok dance - TikTok"), "TikTok dance");
});

test("menuEntries lists a site video's qualities from yt-dlp", () => {
  const page = { kind: "site", site: "YouTube", url: "https://www.youtube.com/watch?v=jNQXAC9IVRw", title: "Me at the zoo" };
  const file = { url: "https://cdn/a.mp4", kind: "file", mime: "video/mp4", size: 2048 };
  assert.deepEqual(ml.menuEntries([file, page], new Map()).map((e) => [e.text, !!e.item]), [
    ["YouTube video · reading qualities…", false],
    ["mp4 file, 2.00 KB", true],
  ]);
  const infos = new Map([[page.url, { ok: true, site: { title: "Me at the zoo", qualities: [
    { label: "240p · 313 kbps · H.264, AAC · MP4", format: "133+140", ext: "mp4", estimate: 1024 },
    { label: "Audio only · 130 kbps · AAC · M4A", format: "140", ext: "m4a" },
  ] } }]]);
  const got = ml.menuEntries([page], infos);
  assert.deepEqual(got.map((e) => e.text), [
    "YouTube video",
    "240p · 313 kbps · H.264, AAC · MP4 · ~1.00 KB",
    "Audio only · 130 kbps · AAC · M4A",
  ]);
  assert.deepEqual([got[1].item.format, got[1].item.ext, got[1].item.estimate, got[1].item.title], ["133+140", "mp4", 1024, "Me at the zoo"]);

  // yt-dlp's title names the file, not the page's: TikTok's page title can
  // be just "TikTok - Make Your Day".
  const tiktok = { kind: "site", site: "TikTok", url: "https://www.tiktok.com/@someone/video/123", title: "" };
  const caption = ml.menuEntries([tiktok], new Map([[tiktok.url, { ok: true, site: { title: "Balas @yola hayu yu? 🔥", qualities: [
    { label: "720p · MP4", format: "h264_720", ext: "mp4" },
  ] } }]]));
  assert.equal(caption[1].item.title, "Balas @yola hayu yu? 🔥");

  const say = (r) => ml.menuEntries([page], new Map([[page.url, r]])).map((e) => [e.text, !!e.item]);
  assert.deepEqual(say({ ok: false, missing: true, error: "yt-dlp not found" }), [["YouTube video · needs yt-dlp (see ODM's Options)", false]]);
  assert.deepEqual(say({ ok: false, refused: true, error: "live streams on video sites are not supported" }),
    [["YouTube video · live streams on video sites are not supported", false]]);
  assert.deepEqual(say({ ok: false, error: "ODM is not running" }), [["YouTube video · best quality (ODM is not running)", true]]);
  // Why yt-dlp could not list the qualities shows, in short.
  assert.deepEqual(say({ ok: false, error: "yt-dlp: Could not copy Chrome cookie database. See  https://github.com/yt-dlp/yt-dlp/issues/7271  for more info" }),
    [["YouTube video · best quality (Could not copy Chrome cookie database)", true]]);
  assert.deepEqual(say({ ok: false, error: "yt-dlp: [youtube] aqz-KE-bpKQ: Sign in to confirm you’re not a bot. Use --cookies-from-browser or --cookies for the authentication." }),
    [["YouTube video · best quality (Sign in to confirm you’re not a bot)", true]]);
});

test("menuEntries offers to record a broadcast yt-dlp found on a page", () => {
  const page = { kind: "site", site: "YouTube", url: "https://www.youtube.com/watch?v=live1234567", title: "Launch" };
  const reply = { ok: true, site: {
    title: "Launch", live: true, manifest: "https://manifest.example/master.m3u8", headers: { "User-Agent": "yt" },
    stream: { kind: "hls", live: true, qualities: [{ label: "1080p · 4.5 Mbps · H.264, AAC" }, { label: "720p · 2.0 Mbps · H.264, AAC" }] },
  } };
  const got = ml.menuEntries([page], new Map([[page.url, reply]]));
  assert.deepEqual(got.map((e) => [e.text, !!e.item]), [
    ["● LIVE · YouTube video", false],
    ["Record · 1080p · 4.5 Mbps · H.264, AAC", true],
    ["Record · 720p · 2.0 Mbps · H.264, AAC", true],
    ["Records until you stop it in ODM", false],
  ]);
  const it = got[1].item;
  assert.deepEqual([it.kind, it.url, it.sitePage, it.quality, it.headers["User-Agent"], it.mime],
    ["stream", "https://manifest.example/master.m3u8", page.url, "1080p · 4.5 Mbps · H.264, AAC", "yt", "application/vnd.apple.mpegurl"]);
  assert.ok(ml.anyLive([page], new Map([[page.url, reply]])));

  // Without the playlist's qualities (ODM could not read it), one row.
  const bare = { ok: true, site: { live: true, manifest: "https://m/x.m3u8" } };
  const rows = ml.menuEntries([page], new Map([[page.url, bare]]));
  assert.equal(rows[1].text, "Record · best quality");
  assert.equal(rows[1].item.quality, undefined);
});

test("menuEntries records an endless stream yt-dlp found on a page", () => {
  const page = { kind: "site", site: "TikTok", url: "https://www.tiktok.com/@someone/live", title: "someone is LIVE" };
  const reply = { ok: true, site: { live: true, kind: "http-live", manifest: "https://pull-flv.example/stage/s.flv?sign=1", headers: { Referer: "t" } } };
  const got = ml.menuEntries([page], new Map([[page.url, reply]]));
  assert.deepEqual(got.map((e) => [e.text, !!e.item]), [
    ["● LIVE · TikTok video", false],
    ["Record · best quality", true],
    ["Records until you stop it in ODM", false],
  ]);
  const it = got[1].item;
  assert.deepEqual([it.kind, it.url, it.sitePage, it.format, it.headers.Referer], ["live", reply.site.manifest, page.url, "FLV", "t"]);

  const dash = { ok: true, site: { live: true, kind: "dash", manifest: "https://fb.example/live.mpd" } };
  const d = ml.menuEntries([page], new Map([[page.url, dash]]))[1].item;
  assert.deepEqual([d.kind, d.format, d.mime], ["stream", "DASH", "application/dash+xml"]);
});

test("menuEntries offers to record an endless stream the player reads", () => {
  const flv = { url: "https://pull-flv.example/stage/s.flv", kind: "live", format: "FLV", at: 5 };
  const file = { url: "https://cdn/v.mp4", kind: "file", size: 9e6, mime: "video/mp4", at: 1 };
  // Not asked about: it is recorded as it comes.
  assert.deepEqual(ml.menuEntries([file, flv], new Map()).map((e) => [e.text, !!e.item]), [
    ["● LIVE · FLV stream", false],
    ["Record · as the player gets it", true],
    ["mp4 file, 8.58 MB", true],
  ]);
  assert.ok(ml.anyLive([flv], new Map()));
});

test("menuEntries marks a live stream the page's player loaded", () => {
  const s = { url: "https://cdn/live.m3u8", kind: "stream", format: "HLS" };
  const listed = { ok: true, stream: { kind: "hls", live: true, note: "Live stream: ODM records it from now until you stop the download.",
    qualities: [{ label: "720p · 2.0 Mbps" }] } };
  assert.deepEqual(ml.menuEntries([s], new Map([[s.url, listed]])).map((e) => e.text), [
    "● LIVE · HLS stream",
    "Record · 720p · 2.0 Mbps",
    "Live stream: ODM records it from now until you stop the download.",
  ]);
  const one = { ok: true, stream: { kind: "hls", live: true, single: true, qualities: [{ label: "As found (one quality)" }] } };
  assert.deepEqual(ml.menuEntries([s], new Map([[s.url, one]])).map((e) => e.text), ["HLS stream · ● Record live"]);
  assert.ok(!ml.anyLive([s], new Map()));
});

test("shortError keeps an error's gist", () => {
  assert.equal(ml.shortError(""), "");
  assert.equal(ml.shortError(undefined), "");
  assert.equal(ml.shortError("yt-dlp: [youtube] abc: Video unavailable"), "Video unavailable");
  assert.equal(ml.shortError("x".repeat(100)).length, 80);
});

test("videoSource takes the address a video plays, else its first <source>", () => {
  assert.deepEqual(ml.videoSource({ currentSrc: "https://cdn.example/a.mp4#t=3", src: "", sources: [] }),
    { url: "https://cdn.example/a.mp4", mime: "", size: 0, kind: "file" });
  // preload="none": nothing picked yet.
  assert.deepEqual(ml.videoSource({ currentSrc: "", src: "", sources: [
    { src: "https://cdn.example/sub.vtt", type: "text/vtt" },
    { src: "https://cdn.example/b_720p.mp4", type: "video/mp4" },
  ] }), { url: "https://cdn.example/b_720p.mp4", mime: "video/mp4", size: 0, kind: "file" });
  assert.equal(ml.videoSource({ currentSrc: "blob:https://site.example/1234", sources: [] }), null);
  assert.equal(ml.videoSource({ currentSrc: "", src: "", sources: [] }), null);
  assert.equal(ml.videoSource({ src: "data:video/mp4;base64,AAAA" }), null);
  assert.deepEqual(ml.videoSource({ src: "https://cdn.example/live/index.m3u8" }),
    { url: "https://cdn.example/live/index.m3u8", mime: "", size: 0, kind: "stream", format: "HLS" });
  assert.equal(ml.videoSource({ sources: [{ src: "https://cdn.example/m.mpd", type: "application/dash+xml" }] }).format, "DASH");
});

test("videoItems gives each video its own address, the rest to the main player", () => {
  const a = { url: "https://cdn.example/a.mp4", mime: "video/mp4", size: 0, kind: "file" };
  const b = { url: "https://cdn.example/b.mp4", mime: "video/mp4", size: 0, kind: "file" };
  // An album: every video plays its own file; the one played was seen.
  const seenB = { url: b.url, mime: "video/mp4", size: 5000000, kind: "file", frameId: 0, at: 7 };
  const got = ml.videoItems([{ own: a, area: 100 }, { own: b, area: 100 }], [seenB], null);
  assert.deepEqual(got.map((l) => l.map((x) => [x.url, x.size])), [[[a.url, 0]], [[b.url, 5000000]]]);

  // A player fed from a playlist (blob:) next to a preview that has its own
  // file: the playlist goes to the player, though the preview is larger.
  const hls = { url: "https://cdn.example/master.m3u8", kind: "stream", format: "HLS", size: 0, at: 1 };
  const got2 = ml.videoItems([{ own: a, area: 900 }, { own: null, area: 400 }], [hls], null);
  assert.deepEqual(got2.map((l) => l.map((x) => x.url)), [[a.url], [hls.url]]);

  // YouTube: the page's video and nothing else, on the largest video.
  const site = { kind: "site", url: "https://www.youtube.com/watch?v=aaaaaaaaaaa" };
  const got3 = ml.videoItems([{ own: null, area: 10 }, { own: null, area: 50 }], [], site);
  assert.deepEqual(got3.map((l) => l.length), [0, 1]);

  // Nothing to offer: no button.
  assert.deepEqual(ml.videoItems([{ own: null, area: 10 }], [], null), [[]]);
  assert.deepEqual(ml.videoItems([], [hls], null), []);
});

test("numberTitle numbers the videos of a page with several", () => {
  assert.equal(ml.numberTitle("Album", 2, 3), "Album 2");
  assert.equal(ml.numberTitle("Album", 1, 1), "Album");
  assert.equal(ml.numberTitle("", 2, 3), "");
});

test("siteKey and buttonOn", () => {
  assert.equal(ml.siteKey("https://www.Example.com/a?b"), "example.com");
  assert.equal(ml.siteKey("http://cdn.example.com:8080/"), "cdn.example.com");
  assert.equal(ml.siteKey("file:///C:/a.html"), "");
  assert.equal(ml.siteKey("not a url"), "");
  assert.equal(ml.buttonOn({}, "a.com"), true);
  assert.equal(ml.buttonOn({ buttons: false }, "a.com"), false);
  assert.equal(ml.buttonOn({ buttonsOff: ["a.com"] }, "a.com"), false);
  assert.equal(ml.buttonOn({ buttonsOff: ["a.com"] }, "b.com"), true);
  assert.equal(ml.buttonOn(undefined, "a.com"), true);
});

test("buttonSpot and spotOf keep the button inside its video", () => {
  const r = { left: 100, top: 50, width: 600, height: 300 };
  // Default: the top-right corner, 8 px in.
  assert.deepEqual(ml.buttonSpot(r, 200, 26, null), { left: 492, top: 58 });
  assert.deepEqual(ml.buttonSpot(r, 200, 26, { x: 0, y: 1 }), { left: 108, top: 316 });
  // Dragged half-way, and back.
  const spot = ml.spotOf(r, 200, 26, 300, 187);
  assert.deepEqual(spot, { x: 0.5, y: 0.5 });
  assert.deepEqual(ml.buttonSpot(r, 200, 26, spot), { left: 300, top: 187 });
  // Dragged past the edge: held at the edge.
  assert.deepEqual(ml.spotOf(r, 200, 26, -500, 9999), { x: 0, y: 1 });
  // The same spot over a smaller video.
  assert.deepEqual(ml.buttonSpot({ left: 0, top: 0, width: 316, height: 142 }, 200, 26, spot), { left: 58, top: 58 });
  // A video narrower than the button: no room, the default place.
  assert.deepEqual(ml.spotOf({ left: 0, top: 0, width: 150, height: 300 }, 200, 26, 40, 8), { x: 1, y: 0 });
  assert.deepEqual(ml.buttonSpot(r, 200, 26, { x: NaN, y: "a" }), { left: 108, top: 58 });
});
