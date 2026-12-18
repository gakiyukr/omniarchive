import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// 開發期代理至本機後端；生產構建輸出 dist/ 由 Go embed。
// 明確設定 base: "/" 確保深層前端路由（如 /automation/parsers）仍以絕對路徑載入靜態資源。
export default defineConfig({
  base: "/",
  plugins: [react(), tailwindcss()],
  server: {
    proxy: {
      "/api": "http://127.0.0.1:8080",
    },
  },
  build: {
    outDir: "dist",
    emptyOutDir: true,
  },
});
