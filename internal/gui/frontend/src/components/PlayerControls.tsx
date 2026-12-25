// The player window's controls: the bar to seek along, the buttons under
// it and their menus. They lie over the video and are white on dark
// whatever the theme.

import { AudioLines, Captions, Check, Gauge, ListVideo, LoaderCircle, Maximize, Minimize, Minus, Pause, Play, Plus, RotateCcw, RotateCw, SkipForward, SlidersHorizontal, Volume1, Volume2, VolumeX } from "lucide-react";
import { type PointerEvent, type ReactNode, useRef, useState } from "react";
import type { PlayFile, PlayInfo } from "../bindings/odm/internal/gui/models";
import { language, t, tf } from "../i18n";
import { cn } from "../lib/utils";
import { type Engine, clock, trackLabel } from "../player";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "./ui/dropdown-menu";
import { menuLabel } from "./ui/menu-styles";

export const speeds = [0.5, 0.75, 1, 1.25, 1.5, 1.75, 2];

// Track is the bar of a slider: value, and buffered behind it, of max.
function Track({ value, buffered = 0, max, label, text, className, onChange, tip }: {
  value: number;
  buffered?: number;
  max: number;
  label: string;
  text: string;
  className?: string;
  onChange: (v: number, done: boolean) => void;
  tip?: (v: number) => string;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [drag, setDrag] = useState<number | null>(null);
  const [hover, setHover] = useState<number | null>(null);
  const at = (e: PointerEvent) => {
    const r = box.current!.getBoundingClientRect();
    return Math.min(1, Math.max(0, (e.clientX - r.left) / r.width)) * max;
  };
  const shown = drag ?? value;
  const percent = (v: number) => (max > 0 ? `${Math.min(100, (v / max) * 100)}%` : "0%");
  return (
    <div
      ref={box}
      role="slider"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={Math.round(max)}
      aria-valuenow={Math.round(shown)}
      aria-valuetext={text}
      className={cn("group relative flex h-5 cursor-pointer items-center", className)}
      onPointerDown={(e) => {
        if (e.button !== 0 || max <= 0) return;
        e.currentTarget.setPointerCapture(e.pointerId);
        setDrag(at(e));
        onChange(at(e), false);
      }}
      onPointerMove={(e) => {
        setHover(at(e));
        if (drag === null) return;
        setDrag(at(e));
        onChange(at(e), false);
      }}
      onPointerUp={(e) => {
        if (drag === null) return;
        onChange(at(e), true);
        setDrag(null);
      }}
      onPointerCancel={() => setDrag(null)}
      onPointerLeave={() => setHover(null)}
    >
      <div className="relative h-1 w-full rounded-full bg-white/25 transition-[height] group-hover:h-1.5">
        <div className="absolute inset-y-0 left-0 rounded-full bg-white/30" style={{ width: percent(buffered) }} />
        <div className="accent-gradient absolute inset-y-0 left-0 rounded-full" style={{ width: percent(shown) }} />
      </div>
      <div className="pointer-events-none absolute size-3.5 -translate-x-1/2 rounded-full bg-white opacity-0 shadow transition-opacity group-hover:opacity-100" style={{ left: percent(shown) }} />
      {tip && hover !== null && max > 0 && (
        <div className="pointer-events-none absolute bottom-5 -translate-x-1/2 rounded bg-black/80 px-1.5 py-0.5 text-xs tabular-nums" style={{ left: percent(hover) }}>
          {tip(hover)}
        </div>
      )}
    </div>
  );
}

const iconButton =
  "inline-flex h-9 min-w-9 shrink-0 items-center justify-center rounded-md px-1.5 text-white outline-none transition-colors hover:bg-white/15 focus-visible:ring-2 focus-visible:ring-white/60 disabled:opacity-40 data-[state=open]:bg-white/15 [&_svg]:size-5";

function Tool({ label, onClick, disabled, children }: { label: string; onClick: () => void; disabled?: boolean; children: ReactNode }) {
  return (
    <button type="button" className={iconButton} title={label} aria-label={label} disabled={disabled} onClick={onClick}>
      {children}
    </button>
  );
}

function Menu({ label, icon, children, onOpen }: { label: string; icon: ReactNode; children: ReactNode; onOpen: (open: boolean) => void }) {
  return (
    <DropdownMenu onOpenChange={onOpen}>
      <DropdownMenuTrigger className={iconButton} title={label} aria-label={label}>
        {icon}
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" side="top" className="max-w-[min(26rem,90vw)]" onCloseAutoFocus={(e) => e.preventDefault()}>
        {children}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

function Choice({ on, onSelect, children }: { on: boolean; onSelect: () => void; children: ReactNode }) {
  return (
    <DropdownMenuItem onSelect={onSelect}>
      <span className="flex w-4 shrink-0">{on && <Check />}</span>
      <span className="truncate">{children}</span>
    </DropdownMenuItem>
  );
}

// Stepper changes a number a step at a time without closing the menu.
function Stepper({ label, value, less, more }: { label: string; value: string; less: () => void; more: () => void }) {
  const step = "inline-flex size-6 items-center justify-center rounded hover:bg-accent [&_svg]:size-3.5";
  return (
    <div className="flex h-8 items-center gap-1 px-2 pl-8 text-sm">
      <span className="mr-3 flex-1">{label}</span>
      <button type="button" className={step} aria-label={tf("%s: less", label)} onClick={less}>
        <Minus />
      </button>
      <span className="w-14 text-center tabular-nums">{value}</span>
      <button type="button" className={step} aria-label={tf("%s: more", label)} onClick={more}>
        <Plus />
      </button>
    </div>
  );
}

const baseName = (p: string) => p.split("/").pop() || p;

export function PlayerControls({ engine, info, next, full, onFull, onMenu, onOther, onOpenSub, onTorrentSub }: {
  engine: Engine;
  info: PlayInfo;
  next?: PlayFile;
  full: boolean;
  onFull: () => void;
  onMenu: (open: boolean) => void;
  onOther: (index: number) => void;
  onOpenSub: () => void;
  onTorrentSub: (index: number) => void;
}) {
  const { state: s, set, seek } = engine;
  const last = useRef(0);
  const of = (type: string) => s.tracks.filter((x) => x.type === type);
  const videos = of("video");
  const audios = of("audio");
  const subs = of("sub");
  const ui = language();
  const loud = s.muted ? 0 : s.volume;
  const maxVolume = engine.mpv ? 150 : 100;
  return (
    <div className="px-4 pb-2 text-white">
      <Track
        label={t("Position")}
        text={clock(s.time)}
        value={s.time}
        buffered={s.buffered}
        max={s.duration}
        tip={clock}
        onChange={(v, done) => {
          // Dragging follows the picture some times a second, at the
          // nearest keyframe; letting go lands on the exact place.
          if (!done && Date.now() - last.current < 150) return;
          last.current = Date.now();
          seek(v, false, done);
        }}
      />
      <div className="flex items-center gap-0.5">
        <Tool label={s.paused ? t("Play") : t("Pause")} onClick={() => (s.ended ? seek(0, false, true) : undefined, set("pause", s.ended ? false : !s.paused))}>
          {s.paused || s.ended ? <Play className="fill-current" /> : <Pause className="fill-current" />}
        </Tool>
        <Tool label={t("Back 10 seconds")} onClick={() => seek(-10, true, true)}>
          <RotateCcw />
        </Tool>
        <Tool label={t("Forward 10 seconds")} onClick={() => seek(10, true, true)}>
          <RotateCw />
        </Tool>
        {next && (
          <Tool label={tf("Next: %s", baseName(next.name))} onClick={() => onOther(next.index)}>
            <SkipForward />
          </Tool>
        )}
        <Tool label={s.muted ? t("Unmute") : t("Mute")} onClick={() => set("mute", !s.muted)}>
          {loud === 0 ? <VolumeX /> : loud < 50 ? <Volume1 /> : <Volume2 />}
        </Tool>
        <Track
          className="hidden w-20 sm:flex"
          label={t("Volume")}
          text={`${Math.round(loud)}%`}
          value={loud}
          max={maxVolume}
          tip={(v) => `${Math.round(v)}%`}
          onChange={(v, done) => {
            if (!done && Date.now() - last.current < 80) return;
            last.current = Date.now();
            if (s.muted) set("mute", false);
            set("volume", Math.round(v));
          }}
        />
        <span className="ml-2 whitespace-nowrap text-xs tabular-nums">
          {clock(s.time)} / {clock(s.duration)}
        </span>
        {s.waiting && <LoaderCircle className="ml-2 size-4 animate-spin" />}
        <span className="flex-1" />
        {info.files.length > 1 && (
          <Menu label={t("Episodes and files")} icon={<ListVideo />} onOpen={onMenu}>
            {info.files.map((f) => (
              <Choice key={f.index} on={f.current} onSelect={() => !f.current && onOther(f.index)}>
                <span title={f.name}>{baseName(f.name)}</span>
              </Choice>
            ))}
          </Menu>
        )}
        {engine.mpv && (
          <Menu label={t("Subtitles")} icon={<Captions />} onOpen={onMenu}>
            <Choice on={!subs.some((x) => x.selected)} onSelect={() => set("sid", "no")}>
              {t("Off")}
            </Choice>
            {subs.map((x) => (
              <Choice key={x.id} on={x.selected} onSelect={() => set("sid", x.id)}>
                {trackLabel(x, ui)}
              </Choice>
            ))}
            {info.subs.length > 0 && (
              <>
                <DropdownMenuSeparator />
                <p className={menuLabel}>{t("In the torrent")}</p>
                {info.subs.map((f) => (
                  <Choice key={f.index} on={false} onSelect={() => onTorrentSub(f.index)}>
                    <span title={f.name}>{f.name}</span>
                  </Choice>
                ))}
              </>
            )}
            <DropdownMenuSeparator />
            <Choice on={false} onSelect={onOpenSub}>
              {t("Open a subtitle file…")}
            </Choice>
            <Stepper label={t("Delay")} value={`${s.subDelay.toFixed(1)} s`} less={() => set("sub-delay", round(s.subDelay - 0.1))} more={() => set("sub-delay", round(s.subDelay + 0.1))} />
            <Stepper label={t("Size")} value={`${Math.round(s.subScale * 100)}%`} less={() => set("sub-scale", Math.max(0.3, round(s.subScale - 0.1)))} more={() => set("sub-scale", Math.min(4, round(s.subScale + 0.1)))} />
          </Menu>
        )}
        {audios.length > 1 && (
          <Menu label={t("Audio track")} icon={<AudioLines />} onOpen={onMenu}>
            {audios.map((x) => (
              <Choice key={x.id} on={x.selected} onSelect={() => set("aid", x.id)}>
                {trackLabel(x, ui)}
              </Choice>
            ))}
          </Menu>
        )}
        {(videos.length > 1 || engine.mpv) && (
          <Menu label={t("Picture")} icon={<SlidersHorizontal />} onOpen={onMenu}>
            {videos.length > 1 && (
              <>
                <p className={menuLabel}>{t("Quality")}</p>
                {[...videos].sort((a, b) => b.height - a.height || b.bitrate - a.bitrate).map((x) => (
                  <Choice key={x.id} on={x.selected} onSelect={() => set("vid", x.id)}>
                    {trackLabel(x, ui)}
                  </Choice>
                ))}
              </>
            )}
            {engine.mpv && (
              <>
                <p className={menuLabel}>{t("Aspect ratio")}</p>
                {["", "16:9", "4:3", "2.35:1"].map((a) => (
                  <Choice key={a} on={(s.aspect === "-1" ? "" : s.aspect) === a} onSelect={() => set("video-aspect-override", a || "-1")}>
                    {a || t("As in the video")}
                  </Choice>
                ))}
              </>
            )}
          </Menu>
        )}
        <Menu label={t("Speed")} icon={s.speed === 1 ? <Gauge /> : <span className="text-xs font-semibold tabular-nums">{s.speed}×</span>} onOpen={onMenu}>
          {speeds.map((v) => (
            <Choice key={v} on={v === s.speed} onSelect={() => set("speed", v)}>
              {v}×
            </Choice>
          ))}
        </Menu>
        <Tool label={full ? t("Leave full screen") : t("Full screen")} onClick={onFull}>
          {full ? <Minimize /> : <Maximize />}
        </Tool>
      </div>
    </div>
  );
}

const round = (v: number) => Math.round(v * 10) / 10;
