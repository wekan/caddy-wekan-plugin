// Writes <format>.golden from collected.json with Node.js WeKan's own
// formatters, which TestExternalFormatsAreWeKans compares Weddy's with:
//   node web/testdata/external/generate.mjs /path/to/wekan
// A text format is the formatter's string; a JSON document is what WeKan's
// sendJsonResult writes, JSON.stringify of it.
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';

const wekan = process.argv[2];
if (!wekan) throw new Error('usage: generate.mjs /path/to/wekan');
const here = path.dirname(new URL(import.meta.url).pathname);
const collected = JSON.parse(fs.readFileSync(path.join(here, 'collected.json'), 'utf8'));
const { formatters } = await import(pathToFileURL(path.join(wekan, 'models/lib/externalExportFormatters.js')).href);
// TickTick's backup is dated: at this fixed time, as the Go test gives it.
const ticktickNow = new Date('2026-11-10T12:00:00.000Z');
const { formatMbox } = await import(pathToFileURL(path.join(wekan, 'models/lib/mailFormat.js')).href);
const { formatEnex } = await import(pathToFileURL(path.join(wekan, 'models/lib/enexFormat.js')).href);
fs.writeFileSync(path.join(here, 'mbox.golden'), formatMbox(structuredClone(collected)));
fs.writeFileSync(path.join(here, 'enex.golden'), formatEnex(structuredClone(collected), { now: ticktickNow }));
const { formatTickTickCsv } = await import(pathToFileURL(path.join(wekan, 'models/lib/ticktickCsvFormat.js')).href);
fs.writeFileSync(path.join(here, 'ticktick.golden'), formatTickTickCsv(structuredClone(collected), ticktickNow));
const { formatFocalboard } = await import(pathToFileURL(path.join(wekan, 'models/lib/focalboardFormat.js')).href);
fs.writeFileSync(path.join(here, 'focalboard.golden'), formatFocalboard(structuredClone(collected), { now: ticktickNow.getTime() }));
const { formatTasksOrgBackup } = await import(pathToFileURL(path.join(wekan, 'models/lib/tasksorgFormat.js')).href);
fs.writeFileSync(path.join(here, 'tasksorg.golden'), JSON.stringify(formatTasksOrgBackup(structuredClone(collected), ticktickNow)));
const { formatSuperProductivity } = await import(pathToFileURL(path.join(wekan, 'models/lib/superProductivityFormat.js')).href);
fs.writeFileSync(path.join(here, 'superproductivity.golden'), formatSuperProductivity(structuredClone(collected), { now: ticktickNow.getTime() }));
const { formatPlannerRows } = await import(pathToFileURL(path.join(wekan, 'models/lib/plannerFormat.js')).href);
fs.writeFileSync(path.join(here, 'planner.golden'), JSON.stringify(formatPlannerRows(structuredClone(collected), ticktickNow)));
const vikunja = await import(pathToFileURL(path.join(wekan, 'models/lib/vikunjaFormat.js')).href);
fs.writeFileSync(path.join(here, 'vikunja.golden'), vikunja.vikunjaArchiveFiles(vikunja.formatVikunja(structuredClone(collected), ticktickNow))['data.json']);
const { formatTaiga } = await import(pathToFileURL(path.join(wekan, 'models/lib/taigaFormat.js')).href);
fs.writeFileSync(path.join(here, 'taiga.golden'), JSON.stringify(formatTaiga(structuredClone(collected), ticktickNow)));
// The Jira export: what collect() gives it, the time spent as its time
// tracking (collected-jira.json).
const jira = JSON.parse(fs.readFileSync(path.join(here, 'collected-jira.json'), 'utf8'));
jira.jiraLabelColors = jira.board.labels.map(({ name, color }) => ({ name, color }));
fs.writeFileSync(path.join(here, 'jira.golden'), JSON.stringify(formatters.jira(jira)));
for (const format of ['markdown', 'opml', 'todotxt', 'taskwarrior', 'zenkit', 'nullboard', 'obsidian', 'orgmode', 'kanri',
  'deck', 'kanboard', 'openproject', 'github', 'gitea', 'forgejo', 'gitlab', 'trello', 'asana',
  'leo', 'meistertask', 'todoist', 'linear', 'clickup', 'pivotal', 'quire', 'redmine', 'notion', 'wrikeworkflow', 'wrike', 'azuredevops', 'mslists', 'teamwork', 'monday', 'businessmap']) {
  const input = structuredClone(collected);
  if (format === 'openproject') {
    input.projectDescription = input.board.description;
    input.openProjectBoardLabels = input.board.labels.map(({ name, color }) => ({ name, color }));
  }
  const out = formatters[format](input);
  fs.writeFileSync(path.join(here, `${format}.golden`), typeof out === 'string' ? out : JSON.stringify(out));
}
