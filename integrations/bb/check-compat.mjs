import { execFileSync } from "node:child_process";
import { cpSync, existsSync, mkdtempSync, readFileSync, readdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

function sdkVersion(value) {
  if (typeof value !== "string" || !/^\d+\.\d+\.\d+$/.test(value)) {
    throw new Error(`Некорректная версия Plugin SDK: ${value}`);
  }
  return value.split(".").map(Number);
}

const source = import.meta.dirname;
const manifest = JSON.parse(readFileSync(join(source, "package.json"), "utf8"));
const minimum = manifest.engines.bbPluginSdk;
const [major, minor, patch] = sdkVersion(minimum);
const scratch = mkdtempSync(join(tmpdir(), "flow-compat-"));
try {
  for (const name of readdirSync(source)) {
    if (name === "package.json" || name === "tsconfig.json" || /\.tsx?$/.test(name)) {
      cpSync(join(source, name), join(scratch, name));
    }
  }

  const skill = "skills/flow/SKILL.md";
  if (!Array.isArray(manifest.bb.skills) || !manifest.bb.skills.includes("skills")) {
    throw new Error("Укажите папку skills в поле bb.skills манифеста.");
  }
  if (!existsSync(join(source, skill))) throw new Error(`Не найден файл ${skill}.`);
  cpSync(join(source, skill), join(scratch, skill));
  const [prefix, header, body] = readFileSync(join(scratch, skill), "utf8").split(/^---\r?$/m, 3);
  if (prefix || !/^name:[ \t]*flow\s*$/m.test(header) || !/^description:[ \t]*\S/m.test(header) || !body?.trim()) {
    throw new Error(`Проверьте имя flow, описание и инструкции в ${skill}.`);
  }

  execFileSync("bb", ["plugin", "build", "."], { cwd: scratch, stdio: "inherit" });
  for (const entry of ["server", "app"]) {
    const meta = JSON.parse(readFileSync(join(scratch, "dist", `${entry}.meta.json`), "utf8"));
    const [hostMajor, hostMinor, hostPatch] = sdkVersion(meta.sdkVersion);
    if (hostMajor !== major || hostMinor < minor || (hostMinor === minor && hostPatch < patch)) {
      throw new Error(`${entry}: SDK ${meta.sdkVersion} несовместим с требованием ${minimum} в пределах major ${major}`);
    }
    console.log(`${entry}: SDK ${meta.sdkVersion}, минимум ${minimum} — OK`);
  }
} catch (error) {
  console.error(error.code === "ENOENT" && error.path === "bb"
    ? "Команда bb не найдена. Проверьте установку BB и переменную PATH."
    : error.message);
  process.exitCode = 1;
} finally {
  rmSync(scratch, { recursive: true, force: true });
}
