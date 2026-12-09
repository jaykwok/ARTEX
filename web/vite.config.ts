import { fileURLToPath, URL } from "node:url";

import tailwindcss from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig, loadEnv } from "vite";

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), "");
  const backend = env.ARTEX_API || env.AUTOPENTEST_API || "http://127.0.0.1:8787";
  const isMock = env.VITE_MOCK === "1";

  return {
    plugins: [
      tailwindcss(),
      react({
        babel: {
          plugins: ["babel-plugin-react-compiler"],
        },
      }),
    ],
    resolve: {
      alias: {
        "@": fileURLToPath(new URL("./src", import.meta.url)),
      },
    },
    envPrefix: ["VITE_"],
    define: {
      __ARTEX_MOCK__: JSON.stringify(isMock),
    },
    server: {
      host: "127.0.0.1",
      port: 5173,
      strictPort: true,
      proxy: isMock
        ? undefined
        : {
            "/api": {
              target: backend,
              changeOrigin: true,
            },
          },
    },
    preview: {
      host: "127.0.0.1",
      port: 5173,
    },
    build: {
      // Keep web/out as the static output directory so build.sh, Dockerfile,
      // install.sh, update.sh, and GitHub Actions embed it into server/webui/dist.
      outDir: "out",
      emptyOutDir: true,
      sourcemap: false,
    },
    esbuild: mode === "production" ? { pure: ["console.log", "console.debug"] } : undefined,
  };
});
