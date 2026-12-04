import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// In dev, Vite serves the UI and proxies API calls to the Go server.
// `secure: false` because the Go server uses its own self-signed CA.
const api = { target: "https://localhost:8443", secure: false };

export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      "^/tnchi\\.chat\\.v1\\.": api, // Connect RPCs: /tnchi.chat.v1.<Service>/<Method>
      "/files": api,
      "/ca.crt": api,
    },
  },
  build: {
    outDir: "dist",
    emptyOutDir: true,
    target: "es2022",
  },
});
