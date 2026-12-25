// What the player window's two engines share (views/PlayerWindow.tsx):
// mpv, drawn under the page by ODM (internal/gui/player.go), and the web
// view's own <video>, where there is no mpv.

import type Hls from "hls.js";
import { type RefObject, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api } from "./api";
import type { PlayInfo } from "./bindings/odm/internal/gui/models";
import { t, tf } from "./i18n";

// PlayerTrack and PlayerState are player.go's, sent as events.
export interface PlayerTrack {
  id: number;
  type: string; // "video", "audio" or "sub"
  title: string;
  lang: string;
  codec: string;
  channels: number;
  height: number;
  bitrate: number;
  selected: boolean;
}

export interface PlayerState {
  token: string;
  loaded: boolean;
  ended: boolean;
  closed: boolean;
  error: string;
  title: string;
  paused: boolean;
  waiting: boolean;
  time: number;
  duration: number;
  buffered: number;
  volume: number;
  muted: boolean;
  speed: number;
  subDelay: number;
  subScale: number;
  aspect: string;
  tracks: PlayerTrack[];
}

export type State = Omit<PlayerState, "token">;

export const blank: State = {
  loaded: false, ended: false, closed: false, error: "", title: "", paused: false, waiting: false, time: 0, duration: 0, buffered: 0,
  volume: 100, muted: false, speed: 1, subDelay: 0, subScale: 1, aspect: "", tracks: [],
};

// Engine is what the controls ask of a player. set takes mpv's names.
export interface Engine {
  state: State;
  mpv: boolean;
  set(name: string, value: string | number | boolean): void;
  seek(seconds: number, relative: boolean, exact: boolean): void;
}

// clock is seconds as "4:05" or "1:02:03".
export function clock(seconds: number): string {
  const s = Math.max(0, Math.floor(Number.isFinite(seconds) ? seconds : 0));
  const two = (n: number) => String(n).padStart(2, "0");
  const h = Math.floor(s / 3600);
  return h > 0 ? `${h}:${two(Math.floor((s % 3600) / 60))}:${two(s % 60)}` : `${Math.floor(s / 60)}:${two(s % 60)}`;
}

// languageName is a track's language in words: "ind" is "Indonesian".
export function languageName(code: string, ui: string): string {
  if (!code || code === "und") return "";
  try {
    const name = new Intl.DisplayNames([ui], { type: "language" }).of(code);
    return name ? name[0].toUpperCase() + name.slice(1) : code;
  } catch {
    return code;
  }
}

// trackLabel names a track in a menu.
export function trackLabel(track: PlayerTrack, ui: string): string {
  if (track.type === "video") {
    const rate = track.bitrate > 0 ? `${(track.bitrate / 1e6).toFixed(1)} Mbit/s` : "";
    return [track.height > 0 ? `${track.height}p` : "", rate].filter(Boolean).join(" · ") || tf("Track %d", track.id);
  }
  const name = [languageName(track.lang, ui), track.title].filter(Boolean).join(" · ") || tf("Track %d", track.id);
  if (track.type !== "audio") return name;
  const layout = track.channels === 6 ? "5.1" : track.channels === 8 ? "7.1" : track.channels > 2 ? `${track.channels} ch` : "";
  const detail = [track.codec.toUpperCase(), layout].filter(Boolean).join(" ");
  return detail ? `${name} (${detail})` : name;
}

// nextTrack is the id after the chosen one of type, "no" (off, for
// subtitles) after the last.
export function nextTrack(tracks: PlayerTrack[], type: string): number | "no" | null {
  const list = tracks.filter((x) => x.type === type);
  if (list.length === 0) return null;
  const at = list.findIndex((x) => x.selected);
  if (at === list.length - 1) return type === "sub" ? "no" : list[0].id;
  return list[at + 1].id;
}

// useMpv plays info in mpv while on. failed is told why it could not.
export function useMpv(token: string, info: PlayInfo | null, on: boolean, failed: (why: string) => void): Engine {
  const [state, setState] = useState<State>(blank);
  const tell = useRef(failed);
  tell.current = failed;
  useEffect(() => {
    if (!on || !info) return;
    let live = true;
    const off = api.onPlayer((s) => {
      if (!live || s.token !== token) return;
      setState(s);
      if (s.error) tell.current(s.error);
    });
    api.playerStart(token).catch((e) => live && tell.current(String((e as Error)?.message ?? e)));
    return () => {
      live = false;
      off();
    };
  }, [token, info, on]);
  // A refused setting (a track that just went) changes nothing to see.
  const set = useCallback((name: string, value: string | number | boolean) => void api.playerSet(token, name, value).catch(() => {}), [token]);
  const seek = useCallback((s: number, relative: boolean, exact: boolean) => void api.playerSeek(token, s, relative, exact).catch(() => {}), [token]);
  return useMemo(() => ({ state, mpv: true, set, seek }), [state, set, seek]);
}

// useWeb plays info in the page's video element while on: a file, or an
// HLS stream through hls.js (WebView2 can answer "maybe" for HLS and then
// fail streams hls.js plays).
export function useWeb(token: string, video: RefObject<HTMLVideoElement | null>, info: PlayInfo | null, on: boolean, failed: (why: string) => void): Engine {
  const [state, setState] = useState<State>(blank);
  const hls = useRef<Hls | null>(null);
  const tell = useRef(failed);
  tell.current = failed;

  useEffect(() => {
    const v = video.current;
    if (!on || !v || !info?.src || info.error || info.kind === "dash") return;
    let gone = false;
    let saved = 0;
    setState(blank);
    const tracks = (): PlayerTrack[] => {
      const h = hls.current;
      if (!h) return [];
      const base = { title: "", lang: "", codec: "", channels: 0, height: 0, bitrate: 0 };
      return [
        ...h.levels.map((l, i) => ({ ...base, id: i, type: "video", height: l.height, bitrate: l.bitrate, selected: h.currentLevel === i })),
        ...h.audioTracks.map((a, i) => ({ ...base, id: i, type: "audio", title: a.name, lang: a.lang ?? "", selected: h.audioTrack === i })),
      ];
    };
    const save = () => {
      saved = Date.now();
      if (v.currentTime > 0) void api.playProgress(token, v.currentTime, Number.isFinite(v.duration) ? v.duration : 0);
    };
    const update = () => {
      if (gone) return;
      let buffered = 0;
      for (let i = 0; i < v.buffered.length; i++) if (v.buffered.start(i) <= v.currentTime + 0.5) buffered = Math.max(buffered, v.buffered.end(i));
      setState({
        ...blank, loaded: v.readyState > 0, ended: v.ended, paused: v.paused, waiting: v.seeking || (!v.paused && v.readyState < 3),
        time: v.currentTime, duration: Number.isFinite(v.duration) ? v.duration : 0, buffered,
        volume: Math.round(v.volume * 100), muted: v.muted, speed: v.playbackRate, tracks: tracks(),
      });
      if (!v.paused && Date.now() - saved > 10_000) save();
    };
    const start = () => {
      if (info.resume > 0) v.currentTime = info.resume;
    };
    const error = () => {
      const code = v.error?.code;
      // 3: it could not be decoded; 4: its format is not one this web view
      // plays (MKV, AVI, H.265 without Windows' extension).
      if (code === 3 || code === 4) tell.current(t("This video's format does not play here."));
      else if (code) tell.current(t("The video could not be loaded. The link may have expired: play it again from the browser."));
    };
    const events = ["timeupdate", "progress", "play", "pause", "waiting", "playing", "seeking", "seeked", "ended", "volumechange", "ratechange", "durationchange"];
    for (const e of events) v.addEventListener(e, update);
    v.addEventListener("loadedmetadata", start, { once: true });
    v.addEventListener("pause", save);
    v.addEventListener("error", error);
    window.addEventListener("pagehide", save);
    const play = () => void v.play().catch(() => {});
    if (info.kind === "hls") {
      void import("hls.js").then(({ default: Hls }) => {
        if (gone) return;
        if (!Hls.isSupported()) {
          if (v.canPlayType("application/vnd.apple.mpegurl")) {
            v.src = info.src;
            play();
          } else tell.current(t("This stream does not play here."));
          return;
        }
        const h = new Hls({ enableWorker: true });
        hls.current = h;
        h.on(Hls.Events.ERROR, (_e, data) => {
          if (data.fatal) tell.current(tf("The stream stopped: %s", data.details));
        });
        h.on(Hls.Events.LEVEL_SWITCHED, update);
        h.loadSource(info.src);
        h.attachMedia(v);
        play();
      });
    } else {
      v.src = info.src;
      play();
    }
    return () => {
      save();
      gone = true;
      for (const e of events) v.removeEventListener(e, update);
      v.removeEventListener("loadedmetadata", start);
      v.removeEventListener("pause", save);
      v.removeEventListener("error", error);
      window.removeEventListener("pagehide", save);
      hls.current?.destroy();
      hls.current = null;
      v.removeAttribute("src");
      v.load();
    };
  }, [token, info, on, video]);

  const set = useCallback((name: string, value: string | number | boolean) => {
    const v = video.current;
    if (!v) return;
    if (name === "pause") value ? v.pause() : void v.play().catch(() => {});
    else if (name === "volume") v.volume = Math.min(1, Number(value) / 100);
    else if (name === "mute") v.muted = value === true;
    else if (name === "speed") v.playbackRate = Number(value);
    else if (name === "vid" && hls.current) hls.current.nextLevel = Number(value);
    else if (name === "aid" && hls.current) hls.current.audioTrack = Number(value);
  }, [video]);
  const seek = useCallback((s: number, relative: boolean) => {
    const v = video.current;
    if (v) v.currentTime = Math.max(0, Math.min(relative ? v.currentTime + s : s, Number.isFinite(v.duration) ? v.duration : Number.MAX_SAFE_INTEGER));
  }, [video]);
  return useMemo(() => ({ state, mpv: false, set, seek }), [state, set, seek]);
}
