import { readFileSync, writeFileSync } from "node:fs";
import { gzipSync } from "node:zlib";
import { build } from "esbuild";

const notices = ["esptool-js/LICENSE", "atob-lite/LICENSE.md", "pako/LICENSE"].map(
  path => path + "\n" + readFileSync("node_modules/" + path, "utf8").trim()
);
notices.push(readFileSync("node_modules/pako/lib/zlib/inflate.js", "utf8").match(/^\/\/ .*(?:\n\/\/.*)+/m)[0]);
const bundle = await build({
  stdin: {
    contents: 'export { ESPLoader, Transport } from "esptool-js"',
    resolveDir: process.cwd(),
  },
  banner: { js: "/*! Bundled and minified for ESP32 WOL\n" + notices.join("\n\n") + "\n*/" },
  bundle: true,
  format: "esm",
  minify: true,
  write: false,
});
writeFileSync("../../server/templates/esptool.js.gz", gzipSync(bundle.outputFiles[0].contents, { level: 9 }));
