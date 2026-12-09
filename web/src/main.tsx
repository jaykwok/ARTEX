import * as React from "react";

import { createRoot } from "react-dom/client";

import { App } from "./App";
import "./app/globals.css";

const rootEl = document.getElementById("root");
if (!rootEl) {
  throw new Error("Missing #root mount element");
}

createRoot(rootEl).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>,
);
