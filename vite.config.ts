import { resolve } from "node:path";
import tailwindcss from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      "@": resolve(import.meta.dirname, "web"),
    },
  },
  publicDir: false,
  build: {
    outDir: "public/dashboard",
    emptyOutDir: true,
    sourcemap: false,
    rollupOptions: {
      input: resolve(import.meta.dirname, "web/main.jsx"),
      output: {
        entryFileNames: "app.js",
        chunkFileNames: "[name]-[hash].js",
        assetFileNames: (asset) =>
          asset.names?.some((name) => name.endsWith(".css"))
            ? "app.css"
            : "[name]-[hash][extname]",
        manualChunks(id) {
          if (!id.includes("/node_modules/")) return undefined;
          const rest = id.slice(id.lastIndexOf("/node_modules/") + "/node_modules/".length);
          const [first = "", second = ""] = rest.split("/");
          const pkg = first.startsWith("@") ? `${first}/${second}` : first;
          if (pkg === "react" || pkg === "react-dom" || pkg === "scheduler") return "vendor-react";
          return undefined;
        },
      },
      // Los componentes shadcn declaran `React.forwardRef(...)` en el nivel
      // superior. Sin esta marca Rollup los trata como efectos secundarios y
      // arrastra Radix Select (y floating-ui) al entry aunque nadie lo use.
      treeshake: {
        moduleSideEffects: (id) =>
          !id.includes("/web/components/ui/") && !id.endsWith("/web/components/ui.jsx"),
      },
    },
  },
});
