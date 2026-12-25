// The New Download form, as the Fyne UI's (internal/ui/dialogs_desktop.go,
// newAddForm): the address, where and under what name to save it, and for a
// stream or a video page its quality and audio and whether to convert it
// to H.265, for a torrent its files.
// Typing the address checks it (after a pause) and the card says what it
// is; Start Download adds and starts it, Download Later only adds it. The
// main window shows the form in a dialog, a download from the browser in a
// window of its own.

import { Download, FolderOpen, ListPlus, LoaderCircle, Play } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { api } from "../api";
import { type AddDefaults, type AddPrefill, type ConvertStatus, CreateRequest, type Item, ProbeResult } from "../bindings/odm/internal/gui/models";
import { categoryLabel, displayName, humanBytes, statusKind, statusLabel, withExt } from "../format";
import { t, tf } from "../i18n";
import { cn } from "../lib/utils";
import { ProbeCard } from "./ProbeCard";
import { mainFile, TorrentFiles } from "./TorrentFiles";
import { ZipPreview } from "./ZipPreview";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogDescription, DialogTitle } from "./ui/dialog";
import { Input, Select } from "./ui/input";

const CHECK_DELAY = 600; // ms after the last key before the address is checked
const TORRENT_POLL = 1000; // ms between looks at a magnet link waiting for its files

// checked says whether the form checks addr before it is added: a web
// address, a magnet link or a .torrent file.
const checked = (addr: string) => addr.startsWith("http") || /^magnet:\?/i.test(addr) || /\.torrent$/i.test(addr);

function Row({ label, htmlFor, children }: { label: string; htmlFor?: string; children: React.ReactNode }) {
  return (
    <>
      <label htmlFor={htmlFor} className="pt-1.5 text-sm text-muted-foreground">
        {label}
      </label>
      <div className="min-w-0">{children}</div>
    </>
  );
}

export function AddForm(props: {
  token: string; // the browser's hand-off, "" for none
  initialURL?: string;
  onDone: () => void; // closes the dialog or the window
  footerClassName?: string;
}) {
  const [defaults, setDefaults] = useState<AddDefaults | null>(null);
  const [pre, setPre] = useState<AddPrefill | null>(null);
  const [url, setUrl] = useState("");
  const [category, setCategory] = useState("Other");
  const [catTouched, setCatTouched] = useState(false);
  const [folder, setFolder] = useState("");
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [connections, setConnections] = useState("8");
  const [queue, setQueue] = useState("Main");
  const [checksum, setChecksum] = useState("");
  const [probe, setProbe] = useState<ProbeResult | null>(null);
  const [checking, setChecking] = useState(false);
  const [quality, setQuality] = useState(0);
  const [audio, setAudio] = useState(0);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [duplicate, setDuplicate] = useState<{ item: Item; start: boolean; sameTorrent: boolean; noAgain: boolean } | null>(null);
  const [zipOpen, setZipOpen] = useState(false);
  // A torrent's files left out, by index, and odm-libtorrent installing.
  const [skip, setSkip] = useState<Set<number>>(new Set());
  const [prio, setPrio] = useState<Record<number, number>>({});
  const [installing, setInstalling] = useState(false);
  const [installed, setInstalled] = useState(-1); // percent of its download, -1 unknown
  // Convert: the finished video to H.265 in MP4; conv says whether this
  // ODM can, and the encoder's download (ffmpeg-enc) while it installs.
  const [convert, setConvert] = useState(false);
  const [conv, setConv] = useState<ConvertStatus | null>(null);
  const [encInstalling, setEncInstalling] = useState(false);
  const [encInstalled, setEncInstalled] = useState(-1);
  const urlRef = useRef<HTMLInputElement>(null);
  // The category before a stream or video page set Video, to put back
  // when the address changes.
  const before = useRef<string | null>(null);
  // The fields as they are now, for an answer that comes later.
  const latest = useRef({ category, catTouched });
  latest.current = { category, catTouched };

  useEffect(() => {
    void Promise.all([api.addDefaults(), props.token ? api.prefill(props.token) : Promise.resolve(null)]).then(([d, p]) => {
      setDefaults(d);
      setConvert(d.convert);
      setFolder(d.folder);
      setConnections(String(d.connections));
      setQueue(d.queue);
      if (p) {
        setPre(p);
        setName(p.fileName);
        setDescription(p.description);
        if (p.category) {
          setCategory(p.category);
          setCatTouched(true); // the browser's choice is kept
        }
      }
      setUrl(p?.url || props.initialURL || "");
    });
  }, [props.token, props.initialURL]);

  // The address field takes the keys once the form is there.
  useEffect(() => {
    if (defaults) urlRef.current?.focus();
  }, [defaults]);

  // apply takes the check of addr in, unless the address changed since.
  const apply = (addr: string, r: ProbeResult) => {
    if (asked.current !== addr) return;
    setChecking(false);
    setProbe(r);
    setQuality(r.quality);
    setAudio(0);
    setName((n) => {
      const v = n || r.fileName;
      return r.kind === "site" && r.qualities[r.quality] ? withExt(v, r.qualities[r.quality].ext) : v;
    });
    if (!latest.current.catTouched) {
      if (r.video) {
        before.current = latest.current.category;
        setCategory("Video");
      } else if (r.category) setCategory(r.category);
    }
  };

  // Check the address once typing pauses; a result for an address since
  // changed is dropped.
  const asked = useRef("");
  useEffect(() => {
    if (!defaults) return;
    const addr = url.trim();
    asked.current = addr;
    setProbe(null);
    setError("");
    if (before.current !== null) {
      setCategory(before.current);
      before.current = null;
    }
    if (!addr) {
      setChecking(false);
      return;
    }
    setChecking(checked(addr));
    setSkip(new Set());
    setPrio({});
    const timer = setTimeout(() => {
      void api.probe(addr, props.token).then((r) => apply(addr, r));
    }, CHECK_DELAY);
    return () => clearTimeout(timer);
    // Only a new address (or the defaults arriving) checks again; the
    // other fields are read as they are when the answer comes.
  }, [url, defaults]);

  const torrent = probe?.kind === "torrent" ? probe.torrent : null;
  // ODM lets go of a torrent it read once the address changes or the form
  // closes (after Start, it is the download's already).
  useEffect(() => {
    if (probe?.kind !== "torrent") return;
    const addr = probe.url;
    return () => void api.dropTorrentProbe(addr);
  }, [probe?.kind, probe?.url]);
  // A magnet link's files come from its peers: look again until they are
  // there, then check the address once more for its name and category.
  useEffect(() => {
    if (!probe || !torrent?.waiting) return;
    const addr = probe.url;
    const timer = setInterval(() => {
      void api.torrentProbe(addr).then(
        (tp) => {
          if (asked.current !== addr) return;
          if (!tp.waiting) {
            clearInterval(timer);
            void api.probe(addr, props.token).then((r) => apply(addr, r));
            return;
          }
          setProbe((p) => (p && p.url === addr && p.torrent ? new ProbeResult({ ...p, torrent: tp }) : p));
        },
        () => clearInterval(timer),
      );
    }, TORRENT_POLL);
    return () => clearInterval(timer);
  }, [probe?.url, torrent?.waiting]);

  useEffect(() => {
    if (!installing) return;
    setInstalled(-1);
    return api.onSetupProgress((p) => {
      if (p.tool === "odm-libtorrent" && p.total > 0) setInstalled(Math.floor((p.done / p.total) * 100));
    });
  }, [installing]);

  const installTorrents = async () => {
    setInstalling(true);
    setError("");
    try {
      await api.installTool("odm-libtorrent");
      const addr = url.trim();
      apply(addr, await api.probe(addr, props.token));
    } catch (e) {
      setError(String((e as Error)?.message ?? e));
    } finally {
      setInstalling(false);
    }
  };

  useEffect(() => {
    if (!encInstalling) return;
    setEncInstalled(-1);
    return api.onSetupProgress((p) => {
      if (p.tool === "ffmpeg-enc" && p.total > 0) setEncInstalled(Math.floor((p.done / p.total) * 100));
    });
  }, [encInstalling]);

  const installEncoder = async () => {
    setEncInstalling(true);
    setError("");
    try {
      await api.installTool("ffmpeg-enc");
      setConv(await api.convertStatus());
    } catch (e) {
      setError(String((e as Error)?.message ?? e));
    } finally {
      setEncInstalling(false);
    }
  };

  const qualities = probe?.qualities ?? [];
  const audios = qualities[quality]?.audios ?? [];
  // A playlist or page the browser sent shows its rows before it is read.
  const waiting = !probe && (pre?.site || pre?.stream) && url.trim() === pre?.url.trim();
  const showQuality = qualities.length > 0 || waiting || probe?.kind === "stream" || probe?.kind === "site";
  // A video, by what the check found or the category chosen; never a
  // torrent, which may be a folder of anything.
  const showConvert = probe?.kind !== "torrent" && (showQuality || probe?.video === true || category === "Video");
  useEffect(() => {
    if (showConvert && !conv) void api.convertStatus().then(setConv);
  }, [showConvert, conv]);
  const canConvert = conv?.state !== "missing";
  // A torrent with its files listed and every one left out has nothing to
  // download.
  const realFiles = (torrent?.files ?? []).filter((f) => !f.pad).length;
  const noFiles = realFiles > 0 && (torrent?.files ?? []).every((f, i) => f.pad || skip.has(i));

  // request is what the form says, to add it.
  const request = (start: boolean, again: boolean) =>
    new CreateRequest({
      token: props.token,
      url,
      folder,
      fileName: name,
      description,
      checksum,
      category,
      queue,
      connections: Number.parseInt(connections, 10) || 0,
      quality,
      audio,
      start,
      again,
      skip: torrent ? [...skip] : [],
      priorities: torrent ? prio : {},
      convert: showConvert ? (convert && canConvert ? "hevc" : "keep") : "",
    });

  const create = async (start: boolean, again: boolean) => {
    setBusy(true);
    setError("");
    try {
      const res = await api.create(request(start, again));
      if (res.duplicate) {
        setDuplicate({ item: res.duplicate, start, sameTorrent: res.sameTorrent, noAgain: res.noAgain });
        return;
      }
      props.onDone();
    } catch (e) {
      setError(String((e as Error)?.message ?? e));
    } finally {
      setBusy(false);
    }
  };

  // Play watches the video without downloading it, in ODM's player window.
  const play = async () => {
    setBusy(true);
    setError("");
    try {
      await api.play(new CreateRequest({ token: props.token, url, fileName: name }));
      props.onDone();
    } catch (e) {
      setError(String((e as Error)?.message ?? e));
    } finally {
      setBusy(false);
    }
  };

  // playFile adds the torrent, started, and watches its file of index
  // while it downloads.
  const playFile = async (index: number) => {
    setBusy(true);
    setError("");
    try {
      await api.playNewTorrent(request(true, false), index);
      props.onDone();
    } catch (e) {
      setError(String((e as Error)?.message ?? e));
    } finally {
      setBusy(false);
    }
  };

  if (!defaults) return <div className="h-96" />;
  const canAdd = url.trim() !== "" && !busy && !torrent?.needsProgram && !noFiles;
  const canPlay = showConvert && /^https?:\/\//i.test(url.trim()) && !busy;
  // A torrent's Play watches its film while it downloads.
  const film = torrent
    ? mainFile(torrent.files.map((f, i) => ({ index: i, path: f.pad ? "" : f.path, size: f.size, wanted: !skip.has(i) })))
    : -1;
  const canPlayFilm = film >= 0 && !busy && !torrent?.needsProgram;

  return (
    <form
      className="flex min-h-0 flex-1 flex-col"
      onSubmit={(e) => {
        e.preventDefault();
        if (canAdd) void create(true, false);
      }}
    >
      <div className="grid grid-cols-[8.5rem_1fr] items-start gap-x-3 gap-y-2.5">
        <Row label={t("URL")} htmlFor="add-url">
          <Input id="add-url" ref={urlRef} value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://" spellCheck={false} />
        </Row>
        <Row label={t("Category")} htmlFor="add-cat">
          <Select
            id="add-cat"
            value={category}
            onChange={(e) => {
              setCategory(e.target.value);
              setCatTouched(true);
              before.current = null;
            }}
          >
            {defaults.categories.map((c) => (
              <option key={c} value={c}>
                {categoryLabel(c)}
              </option>
            ))}
          </Select>
        </Row>
        <Row label={t("Save folder")} htmlFor="add-folder">
          <div className="flex gap-2">
            <Input id="add-folder" value={folder} onChange={(e) => setFolder(e.target.value)} spellCheck={false} />
            <Button type="button" onClick={() => void api.pickFolder(folder).then((d) => d && setFolder(d))}>
              <FolderOpen /> {t("Browse…")}
            </Button>
          </div>
        </Row>
        <Row label={t("File name")} htmlFor="add-name">
          <Input id="add-name" value={name} onChange={(e) => setName(e.target.value)} spellCheck={false} />
        </Row>
        {showQuality && (
          <>
            <Row label={t("Quality")} htmlFor="add-quality">
              <Select
                id="add-quality"
                value={qualities.length ? quality : ""}
                disabled={qualities.length === 0}
                onChange={(e) => {
                  const q = Number(e.target.value);
                  setQuality(q);
                  setAudio(0);
                  if (probe?.kind === "site") setName((n) => withExt(n, qualities[q]?.ext ?? ""));
                }}
              >
                {qualities.length === 0 && <option value="">{waiting ? (pre?.site ? t("Asking yt-dlp…") : t("Reading the playlist…")) : "—"}</option>}
                {qualities.map((q, i) => (
                  <option key={q.label} value={i}>
                    {q.estimate > 0 ? `${q.label} · ~${humanBytes(q.estimate)}` : q.label}
                  </option>
                ))}
              </Select>
            </Row>
            <Row label={t("Audio")} htmlFor="add-audio">
              <Select id="add-audio" value={audios.length ? audio : ""} disabled={audios.length < 2} onChange={(e) => setAudio(Number(e.target.value))}>
                {audios.length === 0 && <option value="">{t("In the video")}</option>}
                {audios.map((a, i) => (
                  <option key={a} value={i}>
                    {a}
                  </option>
                ))}
              </Select>
            </Row>
          </>
        )}
        {showConvert && (
          <Row label={t("Convert")} htmlFor="add-convert">
            <Select id="add-convert" value={convert && canConvert ? "hevc" : "keep"} onChange={(e) => setConvert(e.target.value === "hevc")}>
              <option value="keep">{t("Keep as downloaded")}</option>
              <option value="hevc" disabled={!canConvert}>
                {t("MP4 · H.265 (smaller file)")}
              </option>
            </Select>
            {convert && conv?.state === "install" && (
              <div className="mt-1.5 flex items-center gap-2">
                <p className="min-w-0 flex-1 text-xs text-muted-foreground">
                  {t("Converting needs ffmpeg-enc (about 8 MB), which ODM downloads once from its releases. Without it ODM asks when the download finishes.")}
                </p>
                <Button type="button" size="sm" disabled={encInstalling} onClick={() => void installEncoder()}>
                  {encInstalling ? <LoaderCircle className="animate-spin" /> : <Download />} {encInstalling && encInstalled >= 0 ? `${encInstalled}%` : t("Install")}
                </Button>
              </div>
            )}
            {convert && conv?.state === "ready" && (
              <p className="mt-1.5 text-xs text-muted-foreground">
                {t("Converted once downloaded: on the graphics card when it can, else on the processor, which takes longer. The original is kept if the result is not smaller.")}
              </p>
            )}
            {conv?.state === "missing" && (
              <p className="mt-1.5 text-xs text-muted-foreground">{t("Converting needs an ffmpeg with an H.265 encoder (libx265): install one, or set its path in Options.")}</p>
            )}
          </Row>
        )}
        <Row label={t("Description")} htmlFor="add-desc">
          <Input id="add-desc" value={description} onChange={(e) => setDescription(e.target.value)} />
        </Row>
        {probe?.kind === "torrent" ? (
          <Row label={t("Queue")} htmlFor="add-queue">
            <Select id="add-queue" value={queue} onChange={(e) => setQueue(e.target.value)}>
              {defaults.queues.map((q) => (
                <option key={q} value={q}>
                  {q}
                </option>
              ))}
            </Select>
          </Row>
        ) : (
          <>
            <Row label={t("Connections")} htmlFor="add-conns">
              <div className="flex items-center gap-3">
                <Input id="add-conns" inputMode="numeric" className="w-20" value={connections} onChange={(e) => setConnections(e.target.value.replace(/\D/g, ""))} />
                <label htmlFor="add-queue" className="text-sm text-muted-foreground">
                  {t("Queue")}
                </label>
                <Select id="add-queue" className="flex-1" value={queue} onChange={(e) => setQueue(e.target.value)}>
                  {defaults.queues.map((q) => (
                    <option key={q} value={q}>
                      {q}
                    </option>
                  ))}
                </Select>
              </div>
            </Row>
            <Row label={t("Checksum")} htmlFor="add-sum">
              <Input id="add-sum" value={checksum} onChange={(e) => setChecksum(e.target.value)} placeholder={t("SHA-256, SHA-1 or MD5 (optional)")} spellCheck={false} />
            </Row>
          </>
        )}
      </div>

      <div className="mt-4">
        <ProbeCard
          card={probe?.card ?? null}
          torrent={torrent}
          checking={checking}
          name={name}
          category={category}
          action={
            torrent?.needsProgram ? (
              <Button type="button" size="sm" disabled={installing} onClick={() => void installTorrents()}>
                {installing ? <LoaderCircle className="animate-spin" /> : <Download />} {installing && installed >= 0 ? `${installed}%` : t("Install")}
              </Button>
            ) : (
              probe?.zip && (
                <Button type="button" size="sm" onClick={() => setZipOpen(true)}>
                  {t("Preview…")}
                </Button>
              )
            )
          }
        />
        {torrent && realFiles > 0 && (
          <div className="mt-3">
            <TorrentFiles
              files={torrent.files}
              skip={skip}
              onSkip={setSkip}
              prio={prio}
              onPrio={setPrio}
              onPlay={torrent.needsProgram || busy ? undefined : (i) => void playFile(i)}
            />
          </div>
        )}
        {torrent?.firstTorrent && (
          <p className="mt-2 text-xs text-muted-foreground">{t("Windows may ask whether odm-libtorrent may use the network: allow it, so that peers can reach ODM.")}</p>
        )}
      </div>

      <div className={cn("mt-auto flex items-center gap-2 pt-4", props.footerClassName)}>
        <p className="mr-auto min-w-0 truncate text-xs text-red-600 dark:text-red-400" title={error}>
          {error}
        </p>
        {showConvert && (
          <Button type="button" disabled={!canPlay} title={t("Watch it without downloading it")} onClick={() => void play()}>
            <Play /> {t("Play")}
          </Button>
        )}
        {torrent && film >= 0 && (
          <Button type="button" disabled={!canPlayFilm} title={t("Watch it while it downloads")} onClick={() => void playFile(film)}>
            <Play /> {t("Play")}
          </Button>
        )}
        <Button type="button" disabled={!canAdd} onClick={() => void create(false, false)}>
          <ListPlus /> {t("Download Later")}
        </Button>
        <Button type="button" onClick={props.onDone}>
          {t("Cancel")}
        </Button>
        <Button type="submit" variant="brand" disabled={!canAdd}>
          <Download /> {t("Start Download")}
        </Button>
      </div>

      <ZipPreview open={zipOpen} url={url} token={props.token} name={probe?.fileName || name} onClose={() => setZipOpen(false)} />
      <Dialog open={duplicate !== null} onOpenChange={(o) => !o && setDuplicate(null)}>
        {duplicate && (
          <DialogContent className="max-w-md">
            <div className="space-y-1.5 pr-6">
              <DialogTitle>{t("Duplicate download")}</DialogTitle>
              <DialogDescription>
                {duplicate.sameTorrent
                  ? tf("This torrent is already in the list as “%s” (%s).", displayName(duplicate.item), statusLabel(statusKind(duplicate.item)))
                  : tf("This address is already in the list as “%s” (%s).", displayName(duplicate.item), statusLabel(statusKind(duplicate.item)))}{" "}
                {duplicate.noAgain
                  ? t("ODM runs a torrent once: it can be downloaded again when that one is complete and no longer seeding, or removed.")
                  : t("Downloading it again saves it under a numbered name.")}
              </DialogDescription>
            </div>
            <div className="flex justify-end gap-2">
              <Button type="button" onClick={() => setDuplicate(null)}>
                {t("Cancel")}
              </Button>
              <Button
                type="button"
                variant={duplicate.noAgain ? "brand" : "outline"}
                autoFocus={duplicate.noAgain}
                onClick={() => {
                  void api.openProgress(duplicate.item.id);
                  setDuplicate(null);
                  props.onDone();
                }}
              >
                {t("Show existing")}
              </Button>
              {!duplicate.noAgain && (
                <Button
                  type="button"
                  variant="brand"
                  autoFocus
                  onClick={() => {
                    const start = duplicate.start;
                    setDuplicate(null);
                    void create(start, true);
                  }}
                >
                  {t("Download again")}
                </Button>
              )}
            </div>
          </DialogContent>
        )}
      </Dialog>
    </form>
  );
}
