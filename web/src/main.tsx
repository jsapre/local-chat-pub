import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App.tsx";
import "./styles.css";
import { trackVisualViewport } from "./viewport.ts";

const root = document.getElementById("root");
if (!root) throw new Error("#root missing");

trackVisualViewport();

createRoot(root).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
