// @vitest-environment jsdom
import { expect, test } from "vitest";
import { type PlayerTrack, clock, nextTrack, trackLabel } from "./player";

const track = (o: Partial<PlayerTrack>): PlayerTrack => ({ id: 1, type: "audio", title: "", lang: "", codec: "", channels: 0, height: 0, bitrate: 0, selected: false, ...o });

test("clock", () => {
  expect([0, 65, 3723, Number.NaN].map(clock)).toEqual(["0:00", "1:05", "1:02:03", "0:00"]);
});

test("a track's label", () => {
  expect(trackLabel(track({ lang: "ind", codec: "ac3", channels: 6 }), "en")).toBe("Indonesian (AC3 5.1)");
  expect(trackLabel(track({ type: "sub", lang: "eng", title: "SDH" }), "en")).toBe("English · SDH");
  expect(trackLabel(track({ type: "video", height: 720, bitrate: 2_500_000 }), "en")).toBe("720p · 2.5 Mbit/s");
  expect(trackLabel(track({ type: "sub", id: 3 }), "en")).toBe("Track 3");
});

test("the next track goes round, subtitles through off", () => {
  const subs = [track({ type: "sub", id: 1 }), track({ type: "sub", id: 2, selected: true })];
  expect(nextTrack(subs, "sub")).toBe("no");
  expect(nextTrack([{ ...subs[0] }, { ...subs[1], selected: false }], "sub")).toBe(1);
  expect(nextTrack([track({ id: 1 }), track({ id: 2, selected: true })], "audio")).toBe(1);
  expect(nextTrack([], "audio")).toBeNull();
});
