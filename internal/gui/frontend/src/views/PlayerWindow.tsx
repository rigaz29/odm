// The player window (?view=player&token=…): a video watched without
// downloading it, or a torrent's while it downloads. ODM's proxy on
// 127.0.0.1 serves it (play.go). mpv plays it where ODM has it, drawn
// under this page, which is see-through then; else the page's own <video>
// does, and what that cannot decode goes to a player on the computer.

import { Download, LoaderCircle, MonitorPlay, Pin, PinOff, Sparkles, TriangleAlert } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { api } from "../api";
import type { PlayInfo } from "../bindings/odm/internal/gui/models";
import { PlayerControls, speeds } from "../components/PlayerControls";
import { ToolBar, toolDoneText, useToolProgress } from "../components/ToolProgress";
import { Button } from "../components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "../components/ui/dropdown-menu";
import { t, tf } from "../i18n";
import { cn } from "../lib/utils";
import { clock, nextTrack, useMpv, useWeb } from "../player";

const hideAfter = 2500; // ms without the mouse until the controls go
const nextAfter = 8; // seconds until the next episode plays

const words = (e: unknown) => String((e as Error)?.message ?? e);

export function PlayerWindow({ token }: { token: string }) {
  const [info, setInfo] = useState<PlayInfo | null>(null);
  const [problem, setProblem] = useState("");
  const [onTop, setOnTop] = useState(true); // the window opens on top (windows.go)
  const [note, setNote] = useState("");
  const [full, setFull] = useState(false);
  const [awake, setAwake] = useState(true);
  const [menu, setMenu] = useState(false);
  const [flash, setFlash] = useState("");
  const [resumed, setResumed] = useState(0);
  const [wait, setWait] = useState<number | null>(null);
  const [installing, setInstalling] = useState(false);
  const [progress] = useToolProgress();
  const video = useRef<HTMLVideoElement>(null);

  const load = useCallback(
    (web: boolean) => {
      setProblem("");
      return api.playInfo(token, web).then((i) => {
        setInfo(i);
        setResumed(i.error ? 0 : i.resume);
      });
    },
    [token],
  );
  useEffect(() => {
    api.setTitle(t("ODM Player"));
    void load(false);
  }, [load]);

  const said = info?.error || problem || (info?.engine === "web" && info.kind === "dash" ? t("A DASH stream needs mpv, or a player on your computer.") : "");
  const reason = said && said[0].toUpperCase() + said.slice(1); // ODM's errors start in lower case
  const mpvOn = info?.engine === "mpv" && !info.error;
  // What mpv does not play the web view may: it is asked next.
  const mpv = useMpv(token, info, mpvOn, () => void load(true));
  const web = useWeb(token, video, info, info?.engine === "web" && !reason, setProblem);
  const engine = mpvOn ? mpv : web;
  const s = engine.state;
  // A video page's title is mpv's to find; ODM has only the address's end.
  const title = (mpvOn && info.page && s.loaded && s.title) || info?.title || "";
  useEffect(() => {
    if (title) api.setTitle(`${title} · ${t("ODM Player")}`);
  }, [title]);

  // mpv's picture is under the page: nothing of the page may cover it.
  const through = mpvOn && s.loaded && !s.closed;
  useEffect(() => {
    for (const e of [document.documentElement, document.body]) e.style.background = through ? "transparent" : "#000";
  }, [through]);

  // The controls show while the mouse moves, and while paused.
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const wake = useCallback(() => {
    setAwake(true);
    clearTimeout(timer.current);
    timer.current = setTimeout(() => setAwake(false), hideAfter);
  }, []);
  useEffect(() => wake(), [wake]);
  const shown = awake || menu || s.paused || s.ended || !s.loaded || wait !== null;

  // A word over the video on what a key did.
  const flashTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const say = useCallback((text: string) => {
    setFlash(text);
    clearTimeout(flashTimer.current);
    flashTimer.current = setTimeout(() => setFlash(""), 900);
  }, []);
  useEffect(() => {
    if (!resumed || !s.loaded) return;
    const id = setTimeout(() => setResumed(0), 8000);
    return () => clearTimeout(id);
  }, [resumed, s.loaded]);

  const files = info?.files ?? [];
  const at = files.findIndex((f) => f.current);
  const next = at >= 0 ? files[at + 1] : undefined;
  const other = useCallback(
    (index: number) => {
      setWait(null);
      setNote("");
      api.playOther(token, index).then(() => load(false), (e) => setNote(words(e)));
    },
    [token, load],
  );
  // The next episode, after a moment to say no.
  const ended = s.loaded && s.ended;
  const nextIndex = next?.index;
  useEffect(() => setWait(ended && nextIndex !== undefined ? nextAfter : null), [ended, nextIndex]);
  useEffect(() => {
    if (wait === null || nextIndex === undefined) return;
    if (wait <= 0) {
      other(nextIndex);
      return;
    }
    const id = setTimeout(() => setWait(wait - 1), 1000);
    return () => clearTimeout(id);
  }, [wait, nextIndex, other]);

  const toggleFull = useCallback(() => {
    setFull((f) => {
      api.setFullscreen(!f);
      return !f;
    });
  }, []);
  const toggle = () => {
    if (s.ended) engine.seek(0, false, true);
    engine.set("pause", s.ended ? false : !s.paused);
  };

  const keys = useRef<(e: KeyboardEvent) => void>(() => {});
  keys.current = (e) => {
    if (e.ctrlKey || e.altKey || e.metaKey || menu) return;
    const button = e.target instanceof HTMLButtonElement;
    if (button && (e.key === " " || e.key === "Enter")) return;
    if (e.key === "f") toggleFull();
    else if (e.key === "Escape" && full) toggleFull();
    else if (reason || !s.loaded) return;
    else if (e.key === " " || e.key === "k") toggle();
    else if (e.key === "ArrowLeft" || e.key === "ArrowRight") {
      const by = e.key === "ArrowLeft" ? -5 : 5;
      engine.seek(by, true, true);
      say(by < 0 ? "−5 s" : "+5 s");
    } else if (e.key === "j" || e.key === "l") {
      engine.seek(e.key === "j" ? -10 : 10, true, true);
      say(e.key === "j" ? "−10 s" : "+10 s");
    } else if (e.key === "ArrowUp" || e.key === "ArrowDown") {
      const v = Math.max(0, Math.min(engine.mpv ? 150 : 100, Math.round(s.volume) + (e.key === "ArrowUp" ? 5 : -5)));
      engine.set("volume", v);
      say(`${t("Volume")} ${v}%`);
    } else if (e.key === "m") engine.set("mute", !s.muted);
    else if (e.key === "[" || e.key === "]") {
      const i = speeds.indexOf(s.speed) + (e.key === "[" ? -1 : 1);
      const v = speeds[Math.max(0, Math.min(speeds.length - 1, i))];
      engine.set("speed", v);
      say(`${v}×`);
    } else if (e.key === "c" || e.key === "a") {
      const id = nextTrack(s.tracks, e.key === "c" ? "sub" : "audio");
      if (id !== null) engine.set(e.key === "c" ? "sid" : "aid", id);
    } else if (e.key === "n" && next) other(next.index);
    else if (/^[0-9]$/.test(e.key) && s.duration > 0) engine.seek((s.duration * Number(e.key)) / 10, false, true);
    else return;
    e.preventDefault();
    wake();
  };
  useEffect(() => {
    const key = (e: KeyboardEvent) => keys.current(e);
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, []);

  const failed = (e: unknown) => setNote(words(e));
  const external = (id: string) => {
    setNote("");
    engine.set("pause", true);
    api.playExternal(token, id).catch(failed);
  };
  const pin = () => {
    const now = !onTop;
    setOnTop(now);
    void api.playOnTop(token, now);
  };
  const install = () => {
    setInstalling(true);
    setNote("");
    api
      .installTool("mpv")
      .then(() => {
        if (s.time > 0) return api.playProgress(token, s.time, s.duration);
      })
      .then(() => load(false))
      .catch(failed)
      .finally(() => setInstalling(false));
  };

  const players = info?.players ?? [];
  const offer = info?.engine === "web" && info.canInstall;
  return (
    <main
      className={cn("relative h-full overflow-hidden text-white", !through && "bg-black", !shown && "cursor-none")}
      onPointerMove={wake}
      // A clicked button does not keep the focus: Space goes on pausing.
      onPointerUp={() => setTimeout(() => document.activeElement instanceof HTMLButtonElement && document.activeElement.blur())}
      onPointerLeave={() => !menu && setAwake(false)}
      onWheel={(e) => {
        if (menu || !s.loaded) return;
        const v = Math.max(0, Math.min(engine.mpv ? 150 : 100, Math.round(s.volume) + (e.deltaY < 0 ? 5 : -5)));
        engine.set("volume", v);
        say(`${t("Volume")} ${v}%`);
      }}
    >
      <video ref={video} className={cn("absolute inset-0 size-full", (mpvOn || reason || !info) && "hidden")} />
      {/* The video itself: a click pauses, a double click fills the screen. */}
      {!reason && s.loaded && <div className="absolute inset-0" onClick={toggle} onDoubleClick={toggleFull} />}

      {!reason && !s.loaded && (
        <div className="absolute inset-0 flex items-center justify-center gap-2 text-sm text-zinc-300">
          <LoaderCircle className="size-4 animate-spin" /> {t("Reading the video…")}
        </div>
      )}
      {!reason && mpvOn && s.closed && (
        <div className="absolute inset-0 flex flex-col items-center justify-center gap-3 text-sm">
          <p>{t("The player stopped.")}</p>
          <Button variant="brand" onClick={() => void load(false)}>
            {t("Play again")}
          </Button>
        </div>
      )}
      {reason && (
        <div className="absolute inset-0 flex flex-col items-center justify-center gap-3 p-8 text-center text-sm text-zinc-200">
          <TriangleAlert className="size-6 text-amber-400" />
          <p className="max-w-md">{reason}</p>
          <div className="flex flex-wrap justify-center gap-2">
            {offer && !installing && (
              <Button variant="brand" onClick={install}>
                <Download /> {t("Get mpv (about 29 MB)")}
              </Button>
            )}
            {players.map((p) => (
              <Button key={p.id} className="text-foreground" onClick={() => external(p.id)}>
                <MonitorPlay /> {tf("Open in %s", p.name)}
              </Button>
            ))}
          </div>
          {offer ? (
            <p className="max-w-md text-zinc-400">{t("With mpv this window plays nearly every format, with subtitles and audio tracks. ODM downloads it once from mpv's releases on GitHub.")}</p>
          ) : (
            players.length === 0 && <p className="max-w-md text-zinc-400">{t("Install mpv or VLC to play it, or download it.")}</p>
          )}
        </div>
      )}
      {flash && <div className="pointer-events-none absolute left-1/2 top-16 -translate-x-1/2 rounded-md bg-black/70 px-3 py-1.5 text-sm font-medium tabular-nums">{flash}</div>}

      {/* The title and what to do with the video. */}
      <div className={cn("absolute inset-x-0 top-0 flex items-center gap-2 bg-gradient-to-b from-black/75 to-transparent px-4 pb-8 pt-3 transition-opacity", shown ? "opacity-100" : "pointer-events-none opacity-0")}>
        <div className="min-w-0 flex-1 truncate text-sm font-medium" title={title}>
          {note ? <span className="text-amber-400">{note}</span> : title}
        </div>
        {installing ? (
          <span className="flex w-48 flex-col gap-1">
            <ToolBar p={progress.mpv} label="mpv" />
            <span className="h-3.5 text-right text-[11px] leading-none tabular-nums text-zinc-300">{toolDoneText(progress.mpv)}</span>
          </span>
        ) : (
          offer &&
          !reason && (
            <Button size="sm" className="text-foreground" onClick={install} title={t("With mpv this window plays nearly every format, with subtitles and audio tracks. ODM downloads it once from mpv's releases on GitHub.")}>
              <Sparkles /> {t("Get mpv (about 29 MB)")}
            </Button>
          )
        )}
        {players.length > 0 && !reason && (
          <DropdownMenu onOpenChange={setMenu}>
            <DropdownMenuTrigger asChild>
              <Button size="sm" className="text-foreground">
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
          <Button size="sm" className="text-foreground" onClick={() => api.playDownload(token).catch(failed)}>
            <Download /> {t("Download")}
          </Button>
        )}
        <Button size="sm" variant="ghost" className="hover:bg-white/15" title={onTop ? t("Stop keeping on top") : t("Keep on top")} onClick={pin}>
          {onTop ? <Pin /> : <PinOff />}
        </Button>
      </div>

      {info && !reason && s.loaded && !s.closed && (
        <div className={cn("absolute inset-x-0 bottom-0 bg-gradient-to-t from-black/85 to-transparent pt-10 transition-opacity", shown ? "opacity-100" : "pointer-events-none opacity-0")}>
          {(resumed > 0 || wait !== null) && (
            <div className="mb-2 ml-4 inline-flex items-center gap-3 rounded-md bg-black/75 py-1.5 pl-3 pr-1.5 text-sm">
              {wait !== null && next ? (
                <>
                  <span className="max-w-md truncate">{tf("Next in %d s: %s", wait, next.name.split("/").pop() ?? "")}</span>
                  <Button size="sm" variant="brand" onClick={() => other(next.index)}>
                    {t("Play now")}
                  </Button>
                  <Button size="sm" variant="ghost" className="hover:bg-white/15" onClick={() => setWait(null)}>
                    {t("Cancel")}
                  </Button>
                </>
              ) : (
                <>
                  <span>{tf("Going on from %s", clock(resumed))}</span>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="hover:bg-white/15"
                    onClick={() => {
                      engine.seek(0, false, true);
                      setResumed(0);
                    }}
                  >
                    {t("Start over")}
                  </Button>
                </>
              )}
            </div>
          )}
          <PlayerControls
            engine={engine}
            info={info}
            next={next}
            full={full}
            onFull={toggleFull}
            onMenu={setMenu}
            onOther={other}
            onOpenSub={() => api.playerOpenSub(token).catch(failed)}
            onTorrentSub={(i) => api.playerTorrentSub(token, i).catch(failed)}
          />
        </div>
      )}
    </main>
  );
}
