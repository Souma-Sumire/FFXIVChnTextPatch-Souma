import fs from "node:fs";
import path from "node:path";
import { csvName, folderName } from "./names.ts";
import { generateManifestAndSnapshot, listRelativeFiles } from "./manifest.ts";
import {
  cnColShift,
  materiaMap,
  resolveRsv,
  shoutingReplace,
  specialFile,
  specialFileFallback,
  specialRow,
  specialWord,
} from "./special.ts";

// Windows 沿用原有解包目录；其他平台没有盘符，默认取仓库同级目录，也可用环境变量指定。
const DATAMINING_ROOT = process.env.DATAMINING_ROOT ??
  (process.platform === "win32"
    ? "D:/Github/ffxiv-datamining-hexcode-mixed"
    : path.resolve(import.meta.dirname, "../../ffxiv-datamining-hexcode-mixed"));
const CSV_PATHS = {
  cn: path.join(DATAMINING_ROOT, "chs"),
  ja: path.join(DATAMINING_ROOT, "ja"),
  en: path.join(DATAMINING_ROOT, "en"),
  de: path.join(DATAMINING_ROOT, "de"),
  fr: path.join(DATAMINING_ROOT, "fr"),
} as const;
const OUTPUT_PATH = path.resolve(import.meta.dirname, "../resource/rawexd");
const RESOURCE_PATH = path.resolve(import.meta.dirname, "../resource");
const RULES_PATH = path.join(RESOURCE_PATH, "rules.json");
const TABLES_PATH = path.join(RESOURCE_PATH, "tables.json");

const TOP_KEYS = new Set(["key", "#", "offset", "Int32"]);
const IGNORED_ROOT_CSVS = new Set([
  "CharaMakeName.csv",
  "CreditListText.csv",
  "RacingChocoboName.csv",
  "World.csv",
]);
const NO_TRANSLATION_REG = /^●|翻訳不要|^(?:<hex:[0-9A-Fa-f]+>|[A-Z0-9\\!@#$%^&*()_+\-=/ 《》])+$/;
const SHOUTING_REG = /(?<=(?:“说话”频道.*输入).*?“)(?<str>(?!<hex).+?)(?=”)/;
const SKIP_REG = /（★未使用／削除予定★）/;
const KANA_REG = /[\u3040-\u309f\u30a0-\u30ff]/;
const HAN_REG = /[\u4e00-\u9fff]/;
const HEX_TAG_REG = /<hex:[0-9A-Fa-f]+>/g;

function parseCsv(content: string): string[][] {
  const text = content.replace(/^\ufeff/, "");
  const rows: string[][] = [];
  let row: string[] = [];
  let field = "";
  let inQuotes = false;

  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (inQuotes) {
      if (ch === '"') {
        if (text[i + 1] === '"') {
          field += '"';
          i++;
        } else {
          inQuotes = false;
        }
      } else {
        field += ch;
      }
    } else if (ch === '"' && field.length === 0) {
      inQuotes = true;
    } else if (ch === ",") {
      row.push(field);
      field = "";
    } else if (ch === "\r") {
      if (text[i + 1] === "\n") i++;
      row.push(field);
      rows.push(row);
      row = [];
      field = "";
    } else if (ch === "\n") {
      row.push(field);
      rows.push(row);
      row = [];
      field = "";
    } else {
      field += ch;
    }
  }

  if (field.length > 0 || row.length > 0) {
    row.push(field);
    rows.push(row);
  }

  return rows;
}

function formatCsvField(val: string | undefined): string {
  const s = val ?? "";
  if (s.includes(",") || s.includes('"') || s.includes("\r") || s.includes("\n")) {
    return `"${s.replaceAll('"', '""')}"`;
  }
  return s;
}

function serializeCsv(rows: string[][]): string {
  return `\ufeff${rows.map((r) => r.map(formatCsvField).join(",")).join("\r\n")}\r\n`;
}

function stripHexTags(value: string): string {
  return value.replace(HEX_TAG_REG, "").trim();
}

// 英文标题：去掉 <hex:...> 标记后只由拉丁字母/数字和常见符号组成。
function isEnglishTitle(value: string): boolean {
  const text = stripHexTags(value);
  if (!text || text.length > 60) return false;
  if (/[\u3040-\u30ff\u3400-\u9fff]/.test(text)) return false;
  if (!/[A-Za-z]/.test(text)) return false;
  return /^[A-Za-z0-9][A-Za-z0-9 &'’\-:!?.,/\\+%()\[\]“”"«»™©®]*$/.test(text);
}

// 日文副标题：去掉 <hex:...> 标记后不含拉丁字母，且为短标题。
// 允许纯汉字（如「無人島開拓」「製作」）和含假名的标题。
function isJapaneseSubtitle(value: string): boolean {
  const text = stripHexTags(value);
  if (!text || text.length > 40) return false;
  if (/[A-Za-z]/.test(text)) return false;
  if (KANA_REG.test(text)) return true;
  return HAN_REG.test(text) && text.length <= 12;
}

function readCsvRowMap(filePath: string, targetCols: string[]): Map<string, Record<string, string>> {
  const map = new Map<string, Record<string, string>>();
  if (!fs.existsSync(filePath)) return map;

  const rows = parseCsv(fs.readFileSync(filePath, "utf8"));
  if (rows.length === 0) return map;

  const headerRow = rows[0] ?? [];
  const colIndices = targetCols.map((c) => headerRow.indexOf(c));

  for (let i = 0; i < rows.length; i++) {
    const r = rows[i];
    if (!r) continue;
    const key = r[0]?.trim();
    if (!key || key === "int32") continue;

    const vals: Record<string, string> = {};
    for (let c = 0; c < targetCols.length; c++) {
      const colName = targetCols[c]!;
      const idx = colIndices[c] ?? -1;
      vals[colName] = idx !== -1 ? (r[idx] ?? "") : "";
    }
    map.set(key, vals);
  }

  return map;
}

function resolveCellValue(params: {
  fileName: string;
  col: string;
  rowKey: string;
  ja: string;
  cn: string | undefined;
  en: string | undefined;
  auto?: string;
  getSoumaValue: () => string;
}): string {
  const { fileName, col, rowKey, ja, cn, en, auto, getSoumaValue } = params;

  const spRow = specialRow[fileName]?.[col];
  if (spRow !== undefined) {
    return spRow === "ja" ? ja : (cn ?? "");
  }

  const spFileVal = specialFile[fileName]?.[col]?.[rowKey];
  if (spFileVal !== undefined) {
    return spFileVal;
  }

  // 「英文标题 + 日文副标题」的自动配对结果（见 buildPairOverrides）。
  if (auto !== undefined) {
    return auto;
  }

  if (cn !== undefined) {
    const rsvVal = resolveRsv(cn);
    if (rsvVal !== undefined) {
      return rsvVal;
    }
    if (cn.startsWith("_rsv_")) {
      const souma = getSoumaValue();
      return souma.startsWith("_rsv_") ? "" : souma;
    }
  }

  if (!cn) {
    return specialFileFallback[fileName]?.[col]?.[rowKey] ?? "";
  }

  if (NO_TRANSLATION_REG.test(cn)) {
    return "";
  }

  if (cn === ja && cn === en) {
    return "";
  }

  return cn;
}

const globalSummaryWarnings: string[] = [];

/**
 * 自动识别日服「英文标题 + 日文副标题」的双语排版：
 *
 *   Lobby 1804:  "3"=TANK  "4"=タンク   → 中文只翻了 "3"（防护职业），"4" 为空
 *   Addon 17300/17301: CONFIG SHARE / コンフィグシェア → 中文只翻了标题行
 *
 * 这类条目如果直接按官方中文输出，就会变成「防护职业 + タンク」这种中日混排。
 * 规则是保留英文标题，把官方中文的翻译放进日文副标题的位置。
 *
 * 支持两种形态：
 *   - 同一行的相邻两列（标题列 + 副标题列）
 *   - 相邻两行的同一列（标题行 + 副标题行）
 *
 * 结果只作为 special.ts 手写规则之外的兜底，不会覆盖手写值。
 */
function buildPairOverrides(params: {
  fileName: string;
  jaRows: string[][];
  jaColIndices: number[];
  cnMap: Map<string, Record<string, string>>;
  targetCols: string[];
}): Map<string, Record<string, string>> {
  const { fileName, jaRows, jaColIndices, cnMap, targetCols } = params;
  const overrides = new Map<string, Record<string, string>>();
  if (targetCols.length === 0) return overrides;

  const cnColOf = (col: string): string => cnColShift[fileName]?.[col] ?? col;
  const cnValue = (key: string, col: string): string => {
    const row = cnMap.get(key);
    return row ? (row[cnColOf(col)] ?? "") : "";
  };

  const set = (key: string, col: string, value: string): void => {
    let entry = overrides.get(key);
    if (!entry) {
      entry = {};
      overrides.set(key, entry);
    }
    entry[col] = value;
  };

  const rowsByKey = new Map<string, string[]>();
  for (let i = 1; i < jaRows.length; i++) {
    const row = jaRows[i];
    const key = row?.[0]?.trim();
    if (!key || TOP_KEYS.has(key)) continue;
    rowsByKey.set(key, row);
  }

  // 形态一：同一行内「英文标题列 + 日文副标题列」。
  for (const [key, jaRow] of rowsByKey) {
    if (!cnMap.has(key)) continue;
    for (let c = 0; c + 1 < targetCols.length; c++) {
      const titleCol = targetCols[c]!;
      const subtitleCol = targetCols[c + 1]!;
      const jaTitle = jaRow[jaColIndices[c] ?? -1] ?? "";
      const jaSubtitle = jaRow[jaColIndices[c + 1] ?? -1] ?? "";
      if (!isEnglishTitle(jaTitle) || !isJapaneseSubtitle(jaSubtitle)) continue;
      const cnTitle = cnValue(key, titleCol);
      if (!HAN_REG.test(cnTitle) || cnValue(key, subtitleCol).trim() !== "") continue;
      set(key, titleCol, jaTitle.trim());
      set(key, subtitleCol, cnTitle.trim());
    }
  }

  // 形态二：相邻两行「英文标题行 + 日文副标题行」。
  const numericKeys = [...rowsByKey.keys()]
    .map((key) => Number(key))
    .filter((key) => Number.isInteger(key))
    .sort((a, b) => a - b);
  for (const numericKey of numericKeys) {
    const key = String(numericKey);
    const nextKey = String(numericKey + 1);
    const jaRow = rowsByKey.get(key);
    const jaNextRow = rowsByKey.get(nextKey);
    if (!jaRow || !jaNextRow || !cnMap.has(key) || !cnMap.has(nextKey)) continue;
    for (let c = 0; c < targetCols.length; c++) {
      const col = targetCols[c]!;
      const jaTitle = jaRow[jaColIndices[c] ?? -1] ?? "";
      const jaSubtitle = jaNextRow[jaColIndices[c] ?? -1] ?? "";
      if (!isEnglishTitle(jaTitle) || !isJapaneseSubtitle(jaSubtitle)) continue;
      const cnTitle = cnValue(key, col);
      if (!HAN_REG.test(cnTitle) || cnValue(nextKey, col).trim() !== "") continue;
      set(key, col, jaTitle.trim());
      set(nextKey, col, cnTitle.trim());
    }
  }

  return overrides;
}

function checkKTGTypeWordMissing(params: {
  jaRows: string[][];
  enMap: Map<string, Record<string, string>>;
  deMap: Map<string, Record<string, string>>;
  frMap: Map<string, Record<string, string>>;
  outRows: string[][];
  targetCols: string[];
}): void {
  const warnings: string[] = [];

  const outMap = new Map<string, Record<string, string>>();
  for (let i = 4; i < params.outRows.length; i++) {
    const r = params.outRows[i];
    if (!r || !r[0]) continue;
    const vals: Record<string, string> = {};
    for (let c = 0; c < params.targetCols.length; c++) {
      vals[params.targetCols[c]!] = r[c + 1] ?? "";
    }
    outMap.set(r[0].trim(), vals);
  }

  const jaHeader = params.jaRows[0] ?? [];
  const jaIdx0 = jaHeader.indexOf("0");

  for (let i = 4; i < params.jaRows.length; i++) {
    const r = params.jaRows[i];
    if (!r) continue;
    const key = r[0]?.trim();
    if (!key || TOP_KEYS.has(key)) continue;

    const jaText = (jaIdx0 !== -1 ? r[jaIdx0] : "") ?? "";
    const enText = params.enMap.get(key)?.["0"] ?? "";
    const deText = params.deMap.get(key)?.["0"] ?? "";
    const frText = params.frMap.get(key)?.["0"] ?? "";
    const outEntry = outMap.get(key);
    const cnText = outEntry?.["0"] ?? "";
    const pinyinText = outEntry?.["1"] ?? "";

    if (!jaText && !enText && !deText && !frText) continue;

    if (!cnText || KANA_REG.test(cnText)) {
      warnings.push(
        `  - [Key ${key}] 国际服有内容但汉化缺失 (日: "${jaText}", 英: "${enText}", 德: "${deText}", 法: "${frText}")`,
      );
    } else if (!pinyinText) {
      warnings.push(`  - [Key ${key}] 缺少击键拼音 (词条: "${cnText}")`);
    }
  }

  const extraMaps: Array<[string, Map<string, Record<string, string>>]> = [
    ["英文", params.enMap],
    ["德文", params.deMap],
    ["法文", params.frMap],
  ];
  const reportedExtra = new Set<string>();
  for (const [langLabel, langMap] of extraMaps) {
    for (const [k, vals] of langMap.entries()) {
      if (TOP_KEYS.has(k) || outMap.has(k) || reportedExtra.has(k)) continue;
      const text = vals["0"] ?? "";
      if (text) {
        reportedExtra.add(k);
        warnings.push(`  - [Key ${k}] ${langLabel}端存在新条目但数据表未收录 (${langLabel}: "${text}")`);
      }
    }
  }

  if (warnings.length > 0) {
    const headerMsg = `[警告] KTGTypeWordTextData.csv 检测到 ${warnings.length} 个国际服词条缺少汉化或拼音：`;
    console.warn(`\n${headerMsg}`);
    for (const issue of warnings) {
      console.warn(issue);
    }
    console.warn(`请在 scripts/ktg.ts 中补充对应的中文译名与击键拼音。\n`);
    globalSummaryWarnings.push(headerMsg, ...warnings, `请在 scripts/ktg.ts 中补充对应的中文译名与击键拼音。`);
  }
}

function processRootCsv(fileName: string): void {
  const jaPath = path.join(CSV_PATHS.ja, fileName);
  if (!fs.existsSync(jaPath)) {
    console.warn(`跳过不存在的文件: ${jaPath}`);
    return;
  }

  const cnPath = path.join(CSV_PATHS.cn, fileName);
  const enPath = path.join(CSV_PATHS.en, fileName);
  const soumaPath = path.join(OUTPUT_PATH, fileName);

  const jaRows = parseCsv(fs.readFileSync(jaPath, "utf8"));
  const headerKeys = jaRows[0] ?? [];
  const typeKeys = jaRows[3] ?? [];

  const targetCols =
    fileName === "Quest.csv"
      ? ["0", "1"]
      : headerKeys.slice(1).filter((_, idx) => typeKeys[idx + 1]?.trim() === "String");

  const cnTargetCols = [...new Set([...targetCols, ...Object.values(cnColShift[fileName] ?? {})])];
  const cnMap = readCsvRowMap(cnPath, cnTargetCols);
  const enMap = readCsvRowMap(enPath, targetCols);
  let soumaMap: Map<string, Record<string, string>> | null = null;

  const jaColIndices = targetCols.map((c) => headerKeys.indexOf(c));
  const pairOverrides = buildPairOverrides({ fileName, jaRows, jaColIndices, cnMap, targetCols });
  if (pairOverrides.size > 0) {
    console.log(`  ${fileName}: 自动识别 ${pairOverrides.size} 条「英文标题 + 日文副标题」`);
  }
  const outRows: string[][] = [["key", ...targetCols]];

  for (let i = 1; i < jaRows.length; i++) {
    const r = jaRows[i];
    if (!r) continue;
    const rowKey = r[0]?.trim();
    if (!rowKey || rowKey === "int32") continue;

    if (TOP_KEYS.has(rowKey)) {
      outRows.push([rowKey, ...jaColIndices.map((idx) => (idx !== -1 ? (r[idx] ?? "") : ""))]);
      continue;
    }

    const cnRow = cnMap.get(rowKey);
    const enRow = enMap.get(rowKey);
    const autoRow = pairOverrides.get(rowKey);
    const outRow: string[] = [rowKey];

    for (let c = 0; c < targetCols.length; c++) {
      const col = targetCols[c]!;
      const jaIdx = jaColIndices[c] ?? -1;
      const ja = jaIdx !== -1 ? (r[jaIdx] ?? "") : "";
      const shiftedCol = cnColShift[fileName]?.[col] ?? col;
      const cn = cnRow ? (cnRow[shiftedCol] ?? "") : undefined;
      const en = enRow ? (enRow[col] ?? "") : undefined;

      const rawVal = resolveCellValue({
        fileName,
        col,
        rowKey,
        ja,
        cn,
        en,
        auto: autoRow?.[col],
        getSoumaValue: () => {
          if (!soumaMap) {
            soumaMap = readCsvRowMap(soumaPath, targetCols);
          }
          return soumaMap.get(rowKey)?.[col] ?? "";
        },
      });

      outRow.push(rawVal.replaceAll(/\r?\n/g, "<hex:02100103>"));
    }

    outRows.push(outRow);
  }

  fs.mkdirSync(OUTPUT_PATH, { recursive: true });
  fs.writeFileSync(soumaPath, serializeCsv(outRows), "utf8");

  if (fileName === "KTGTypeWordTextData.csv") {
    const deMap = readCsvRowMap(path.join(CSV_PATHS.de, fileName), targetCols);
    const frMap = readCsvRowMap(path.join(CSV_PATHS.fr, fileName), targetCols);
    checkKTGTypeWordMissing({ jaRows, enMap, deMap, frMap, outRows, targetCols });
  }
}

function readDialogueMap(filePath: string): Map<string, string> {
  const map = new Map<string, string>();
  if (!fs.existsSync(filePath)) return map;

  const rows = parseCsv(fs.readFileSync(filePath, "utf8"));
  for (let i = 1; i < rows.length; i++) {
    const r = rows[i];
    const id = r?.[1];
    if (id) {
      map.set(id, r[2] ?? "");
    }
  }
  return map;
}

function processFolderCsv(relPath: string): void {
  const jaPath = path.join(CSV_PATHS.ja, relPath);
  const cnPath = path.join(CSV_PATHS.cn, relPath);
  const enPath = path.join(CSV_PATHS.en, relPath);
  const outPath = path.join(OUTPUT_PATH, relPath);

  const jaRows = parseCsv(fs.readFileSync(jaPath, "utf8"));
  const cnMap = readDialogueMap(cnPath);
  const enMap = readDialogueMap(enPath);
  const shoutingCollect = new Set<string>();

  for (let i = 0; i < jaRows.length; i++) {
    const r = jaRows[i];
    if (!r) continue;
    const key = r[0] ?? "";
    if (TOP_KEYS.has(key)) continue;
    const textId = r[1] ?? "";
    const cnText = cnMap.get(textId) ?? "";
    const m = cnText.match(SHOUTING_REG);
    if (m?.[0]) {
      shoutingCollect.add(m[0]);
    }
  }

  const outRows: string[][] = [];
  for (let i = 0; i < jaRows.length; i++) {
    const r = jaRows[i];
    if (!r) continue;
    const key = r[0] ?? "";
    const textId = r[1] ?? "";
    const jaText = r[2] ?? "";

    if (TOP_KEYS.has(key)) {
      outRows.push([key, textId, jaText]);
      continue;
    }

    const cnText = cnMap.get(textId);
    const enText = enMap.get(textId);

    if (SKIP_REG.test(jaText)) {
      outRows.push([key, textId, cnText || ""]);
      continue;
    }

    const c1 = cnText ?? "";
    let c2: string;

    if (shoutingReplace[textId] !== undefined) {
      c2 = shoutingReplace[textId]!;
    } else if (/^TEXT_\w+_\w+_(SAY|SAYTODO)_/.test(textId) && enText !== undefined) {
      c2 = enText;
    } else {
      c2 = c1.replace(SHOUTING_REG, (value) => {
        const match = enText?.match(/“(?<str>.+?)”/);
        return match?.groups?.["str"] ?? value;
      });
      if (shoutingCollect.has(c1) && /^TEXT_.+(?:TODO|SYSTEM)/.test(textId) && enText !== undefined) {
        c2 = enText;
      }
    }

    outRows.push([key, textId, c2]);
  }

  fs.mkdirSync(path.dirname(outPath), { recursive: true });
  fs.writeFileSync(outPath, serializeCsv(outRows), "utf8");
}

function walkFolder(relDir: string): void {
  const fullJaDir = path.join(CSV_PATHS.ja, relDir);
  if (!fs.existsSync(fullJaDir)) return;

  for (const entry of fs.readdirSync(fullJaDir, { withFileTypes: true })) {
    if (entry.name === ".git") continue;
    const relPath = path.join(relDir, entry.name);
    if (entry.isDirectory()) {
      walkFolder(relPath);
    } else if (entry.name.endsWith(".csv")) {
      processFolderCsv(relPath);
    }
  }
}

function detectNewCsvTables(): void {
  if (!fs.existsSync(CSV_PATHS.cn)) {
    console.warn(`[提示] 未找到解包数据源 ${CSV_PATHS.cn}，跳过新表检测；可用 DATAMINING_ROOT 指定路径。`);
    return;
  }
  const knownFiles = new Set(Object.keys(csvName).map((name) => `${name}.csv`));
  const chsFiles = fs
    .readdirSync(CSV_PATHS.cn)
    .filter((f) => f.endsWith(".csv") && !knownFiles.has(f) && !IGNORED_ROOT_CSVS.has(f));

  const newTables: string[] = [];
  for (const fileName of chsFiles) {
    const jaPath = path.join(CSV_PATHS.ja, fileName);
    const enPath = path.join(CSV_PATHS.en, fileName);
    if (!fs.existsSync(jaPath) || !fs.existsSync(enPath)) continue;

    const cnText = fs.readFileSync(path.join(CSV_PATHS.cn, fileName), "utf8");
    const headerLines = cnText.split(/\r?\n/, 5);
    if (headerLines.length < 5 || !headerLines[3]?.includes("String")) continue;

    if (!/[\u4e00-\u9fa5]/.test(cnText)) continue;
    const jaText = fs.readFileSync(jaPath, "utf8");
    const enText = fs.readFileSync(enPath, "utf8");
    if (cnText !== jaText && cnText !== enText) {
      newTables.push(fileName.replace(/\.csv$/, ""));
    }
  }

  if (newTables.length > 0) {
    console.warn(`\n[提示] 检测到解包目录中存在未收录至 scripts/names.ts 的新中文表（共 ${newTables.length} 个）：`);
    for (const table of newTables) {
      console.warn(`  - ${table}`);
    }
    console.warn("");
  }
}

function writeRulesFile(): void {
  const rules = {
    specialWord,
    materiaMap,
  };
  fs.writeFileSync(RULES_PATH, `${JSON.stringify(rules, null, 2)}\n`, "utf8");
  console.log(`已生成运行期规则数据: ${path.relative(RESOURCE_PATH, RULES_PATH)}`);
}

function writeTablesFile(): void {
  const files = listRelativeFiles(OUTPUT_PATH, "")
    .map((file) => file.replace(/\.csv$/i, ""))
    .sort();
  const doc = {
    folders: folderName,
    tables: csvName,
    files,
  };
  fs.writeFileSync(TABLES_PATH, `${JSON.stringify(doc, null, 2)}\n`, "utf8");
  console.log(`已生成表名索引: ${path.relative(RESOURCE_PATH, TABLES_PATH)}（${Object.keys(csvName).length} 个根表，${files.length} 个文件）`);
}


function main(): void {
  const args = new Set(process.argv.slice(2));
  const singleFileArg = process.argv.slice(2).find((a) => a.endsWith(".csv"));

  if (singleFileArg) {
    const baseName = path.basename(singleFileArg);
    console.log(`仅处理指定根目录 CSV 文件: ${baseName}`);
    processRootCsv(baseName);
    if (globalSummaryWarnings.length > 0) {
      console.warn("\n" + "=".repeat(80));
      console.warn("[注意] CSV 数据处理完成，但检测到以下未汉化词条，请及时处理：");
      for (const msg of globalSummaryWarnings) {
        console.warn(msg);
      }
      console.warn("=".repeat(80) + "\n");
    }
    return;
  }

  const runRoot = !args.has("--folder");
  const runFolder = !args.has("--root");


  if (runRoot) {
    detectNewCsvTables();
    const fileNames = Object.keys(csvName).map((name) => `${name}.csv`);
    console.log(`开始处理根目录 CSV 文件（共 ${fileNames.length} 个）...`);
    for (const fileName of fileNames) {
      processRootCsv(fileName);
    }
    console.log("根目录 CSV 文件处理完成。");
  }

  if (runFolder) {
    const folders = Object.keys(folderName);
    console.log(`开始处理子目录 CSV 文件（共 ${folders.length} 个目录）...`);
    for (const folder of folders) {
      walkFolder(folder);
    }
    console.log("子目录 CSV 文件处理完成。");
  }

  writeRulesFile();
  writeTablesFile();
  generateManifestAndSnapshot();

  if (globalSummaryWarnings.length > 0) {
    console.warn("\n" + "=".repeat(80));
    console.warn("[注意] CSV 数据处理完成，但检测到以下未汉化词条，请及时处理：");
    for (const msg of globalSummaryWarnings) {
      console.warn(msg);
    }
    console.warn("=".repeat(80) + "\n");
  }
}

main();

