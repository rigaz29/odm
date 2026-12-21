// @vitest-environment jsdom
//
// The New Download window's Convert row: shown for a video (a stream, a
// video page, a file in Video), never for other files or a torrent; its
// choice goes with the download ("hevc" or "keep", "" when not shown), and
// ffmpeg-enc can be installed from it when this ODM has no encoder.

import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { api } from "../api";
import { ConvertStatus, type CreateRequest } from "../bindings/odm/internal/gui/models";
import { AddForm } from "./AddForm";

beforeAll(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
});

let root: Root | null = null;
afterEach(() => {
  if (root) act(() => root!.unmount());
  root = null;
  document.body.innerHTML = "";
  vi.restoreAllMocks();
  vi.useRealTimers();
});

async function open(url: string) {
  vi.useFakeTimers();
  const host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(<AddForm token="" initialURL={url} onDone={() => {}} />));
  // The address is checked after a pause, and the stand-in answers late.
  await act(async () => {
    await vi.advanceTimersByTimeAsync(2000);
  });
}

const convertRow = () => document.getElementById("add-convert") as HTMLSelectElement | null;

function choose(sel: HTMLSelectElement, value: string) {
  act(() => {
    const set = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!;
    set.call(sel, value);
    sel.dispatchEvent(new Event("change", { bubbles: true }));
  });
}

async function addLater(): Promise<CreateRequest> {
  const create = vi.spyOn(api, "create");
  const later = [...document.querySelectorAll("button")].find((b) => b.textContent?.includes("Download Later"))!;
  await act(async () => {
    later.click();
    await vi.advanceTimersByTimeAsync(10);
  });
  expect(create).toHaveBeenCalledTimes(1);
  return create.mock.calls[0][0];
}

describe("the Convert row", () => {
  it("sends the choice for a stream", async () => {
    await open("https://cdn.example.com/show/master.m3u8");
    const sel = convertRow();
    expect(sel).not.toBeNull();
    expect(sel!.value).toBe("keep");
    choose(sel!, "hevc");
    // No encoder here yet: the row offers to install ffmpeg-enc.
    expect(document.body.textContent).toContain("Converting needs ffmpeg-enc");
    expect((await addLater()).convert).toBe("hevc");
  });

  it("is not shown for a file that is not a video", async () => {
    await open("https://releases.example.com/tool.zip");
    expect(convertRow()).toBeNull();
    expect((await addLater()).convert).toBe("");
  });

  it("is not shown for a torrent", async () => {
    await open("magnet:?xt=urn:btih:" + "c".repeat(40));
    expect(convertRow()).toBeNull();
  });

  it("cannot convert without an ffmpeg that encodes", async () => {
    vi.spyOn(api, "convertStatus").mockResolvedValue(new ConvertStatus({ state: "missing" }));
    await open("https://www.youtube.com/watch?v=abc");
    const sel = convertRow()!;
    const hevc = [...sel.options].find((o) => o.value === "hevc")!;
    expect(hevc.disabled).toBe(true);
    expect(document.body.textContent).toContain("libx265");
    expect((await addLater()).convert).toBe("keep");
  });
});
