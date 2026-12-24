// Every ODM window loads this page; ?view= says which one it is: the main
// window (none), New Download (add), a download's progress (progress), the
// download complete window (complete), the Options (options), the
// Scheduler (scheduler), a scheduler notice (notice), the Setup window
// (setup) or a player window (player). See internal/gui/windows.go.

import { createRoot } from "react-dom/client";
import { App } from "./App";
import { useAppearance } from "./appearance";
import { TooltipProvider } from "./components/ui/tooltip";
import "./styles.css";
import { AddWindow } from "./views/AddWindow";
import { CompleteWindow } from "./views/CompleteWindow";
import { NoticeWindow } from "./views/NoticeWindow";
import { OptionsWindow } from "./views/OptionsWindow";
import { PlayerWindow } from "./views/PlayerWindow";
import { ProgressWindow } from "./views/ProgressWindow";
import { SchedulerWindow } from "./views/SchedulerWindow";
import { SetupWindow } from "./views/SetupWindow";

const q = new URLSearchParams(location.search);

function Window() {
  const appearance = useAppearance();
  if (!appearance) return null;
  switch (q.get("view")) {
    case "add":
      return <AddWindow token={q.get("token") ?? ""} />;
    case "progress":
      return <ProgressWindow id={q.get("id") ?? ""} />;
    case "complete":
      return <CompleteWindow id={q.get("id") ?? ""} />;
    case "options":
      return <OptionsWindow tab={q.get("tab") ?? ""} />;
    case "scheduler":
      return <SchedulerWindow newQueue={q.get("new") === "1"} />;
    case "notice":
      return <NoticeWindow q={q} />;
    case "setup":
      return <SetupWindow />;
    case "player":
      return <PlayerWindow token={q.get("token") ?? ""} />;
  }
  return <App />;
}

createRoot(document.getElementById("root")!).render(
  <TooltipProvider delayDuration={400}>
    <Window />
  </TooltipProvider>,
);
