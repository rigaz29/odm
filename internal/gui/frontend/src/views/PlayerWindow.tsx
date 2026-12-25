// The player window (?view=player&token=…): a video watched without
// downloading it. ODM's proxy on 127.0.0.1 fetches it as the browser
// would (play.go); this page plays a file or an HLS stream (hls.js, or
// the web view's own HLS where it has no Media Source). DASH, and what the
// web view cannot decode, go to a player on the computer.

import { Download, LoaderCircle, MonitorPlay, Pin, PinOff, TriangleAlert } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { api } from "../api";
import type { PlayInfo } from "../bindings/odm/internal/gui/models";
import { Button } from "../components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "../components/ui/dropdown-menu";
import { t, tf } from "../i18n";

type Hls = import("hls.js").default;

export function PlayerWindow({ token }: { token: string }) {
  const [info, setInfo] = useState<PlayInfo | null>(null);
  const [problem, setProblem] = useState("");
  const [onTop, setOnTop] = useState(true); // the window opens on top (windows.go)
  const [note, setNote] = useState("");
  const video = useRef<HTMLVideoElement>(null);

  useEffect(() => {
    let live = true;
    api.setTitle(t("ODM Player"));
    api.playInfo(token).then((i) => {
      if (!live) return;
      setInfo(i);
      if (i.title) api.setTitle(`${i.title} · ${t("ODM Player")}`);
    });
    return () => {
      live = false;
    };
  }, [token]);

  // The source, once known. HLS goes through hls.js first: WebView2 can
  // answer "maybe" for HLS and then fail streams hls.js plays.
  useEffect(() => {
    const v = video.current;
    if (!v || !info || !info.src || info.error) return;
    if (info.kind === "dash") return;
    let hls: Hls | null = null;
    let gone = false;
    if (info.kind === "hls") {
      void import("hls.js").then(({ default: Hls }) => {
        if (gone) return;
        if (!Hls.isSupported()) {
          if (v.canPlayType("application/vnd.apple.mpegurl")) {
            v.src = info.src;
            void v.play().catch(() => {});
          } else setProblem(t("This stream does not play here."));
          return;
        }
        hls = new Hls({ enableWorker: true });
        hls.on(Hls.Events.ERROR, (_e, data) => {
          if (data.fatal) setProblem(tf("The stream stopped: %s", data.details));
        });
        hls.loadSource(info.src);
        hls.attachMedia(v);
        void v.play().catch(() => {});
      });
    } else {
      v.src = info.src;
      void v.play().catch(() => {});
    }
    return () => {
      gone = true;
      hls?.destroy();
      v.removeAttribute("src");
      v.load();
    };
  }, [info]);

  // Space plays or pauses, F goes full screen, as in most players.
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      const v = video.current;
      if (!v || e.target instanceof HTMLButtonElement) return;
      if (e.key === " " || e.key === "k") {
        e.preventDefault();
        if (v.paused) void v.play();
        else v.pause();
      } else if (e.key === "f") {
        if (document.fullscreenElement) void document.exitFullscreen();
        else void v.requestFullscreen();
      }
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, []);

  const failed = (e: unknown) => setNote(String((e as Error)?.message ?? e));
  const external = (id: string) => {
    setNote("");
    video.current?.pause();
    api.playExternal(token, id).catch(failed);
  };
  const pin = () => {
    const next = !onTop;
    setOnTop(next);
    void api.playOnTop(token, next);
  };

  const said = info?.error || problem || (info?.kind === "dash" ? t("A DASH stream plays in a player on your computer.") : "");
  const reason = said && said[0].toUpperCase() + said.slice(1); // ODM's errors start in lower case
  const players = info?.players ?? [];

  return (
    <main className="flex h-full flex-col bg-black text-foreground">
      <div className="relative min-h-0 flex-1">
        {!info && (
          <div className="absolute inset-0 flex items-center justify-center gap-2 text-sm text-zinc-300">
            <LoaderCircle className="size-4 animate-spin" /> {t("Reading the video…")}
          </div>
        )}
        {info && reason && (
          <div className="absolute inset-0 flex flex-col items-center justify-center gap-3 p-8 text-center text-sm text-zinc-200">
            <TriangleAlert className="size-6 text-amber-400" />
            <p className="max-w-md">{reason}</p>
            {players.length > 0 ? (
              <div className="flex flex-wrap justify-center gap-2">
                {players.map((p) => (
                  <Button key={p.id} variant="brand" onClick={() => external(p.id)}>
                    <MonitorPlay /> {tf("Open in %s", p.name)}
                  </Button>
                ))}
              </div>
            ) : (
              <p className="max-w-md text-zinc-400">{t("Install mpv or VLC to play it, or download it.")}</p>
            )}
          </div>
        )}
        <video
          ref={video}
          className={reason || !info ? "hidden" : "size-full bg-black"}
          controls
          autoPlay
          onError={() => {
            const code = video.current?.error?.code;
            // 3: it could not be decoded; 4: its format is not one this
            // web view plays (MKV, AVI, H.265 without Windows' extension).
            if (code === 3 || code === 4) setProblem(t("This video's format does not play here."));
            else if (code) setProblem(t("The video could not be loaded. The link may have expired: play it again from the browser."));
          }}
        />
      </div>
      <div className="flex items-center gap-2 border-t border-zinc-800 bg-zinc-950 px-3 py-2 text-zinc-100">
        <div className="min-w-0 flex-1 truncate text-sm" title={info?.title}>
          {note ? <span className="text-amber-400">{note}</span> : info?.title}
        </div>
        {players.length > 0 && (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button size="sm">
                <MonitorPlay /> {t("Open in…")}
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              {players.map((p) => (
                <DropdownMenuItem key={p.id} onSelect={() => external(p.id)}>
                  {p.name}
                </DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>
        )}
        {info?.download && (
          <Button size="sm" onClick={() => api.playDownload(token).catch(failed)}>
            <Download /> {t("Download")}
          </Button>
        )}
        <Button size="sm" variant="ghost" title={onTop ? t("Stop keeping on top") : t("Keep on top")} onClick={pin}>
          {onTop ? <Pin /> : <PinOff />}
        </Button>
      </div>
    </main>
  );
}
