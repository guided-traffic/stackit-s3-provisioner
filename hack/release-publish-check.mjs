// Runs one complete release with the installed semantic-release and the
// configuration from .releaserc.json, against a throwaway repository and a fake
// GitHub API on localhost: nothing leaves the machine and no token is needed.
//
// release-notes-check.mjs proves that the notes render. The plugins that push
// the badge commit and create the GitHub release run only in the Semantic
// Release job on main, after the merge, so without this check a pull request
// that breaks one of them is green, and Renovate merges a green pull request on
// its own. It asserts on what arrived - the release request, the tag and the
// pushed commit - not on the exit status alone.
//
// Run it through `make release-notes-check`, which installs the dependencies
// from package-lock.json with `npm ci`.
import { execFileSync, spawn } from "node:child_process";
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";

const TIMEOUT_MS = 60_000;
const BADGE = ".github/badges/coverage.json";
const cwd = process.cwd();
const projectRequire = createRequire(join(cwd, "package.json"));

const { repository } = projectRequire("./package.json");
const slug = new URL(repository.url).pathname.replace(/^\/|\.git$/g, "");

const packagePath = projectRequire.resolve("semantic-release/package.json");
const { bin, version } = JSON.parse(readFileSync(packagePath, "utf8"));
const cli = join(dirname(packagePath), typeof bin === "string" ? bin : bin["semantic-release"]);

const tmp = mkdtempSync(join(tmpdir(), "release-publish-check-"));
const work = join(tmp, "work");
const remote = join(tmp, "remote.git");

// A fresh environment instead of process.env: on a runner, the GITHUB_* and CI
// variables would tell semantic-release that it runs for a pull request, and it
// would skip the release. The insteadOf entry sends every push meant for the
// real repository URL to the local bare repository.
const env = {
  PATH: process.env.PATH,
  HOME: tmp,
  GIT_CONFIG_NOSYSTEM: "1",
  GIT_CONFIG_COUNT: "1",
  GIT_CONFIG_KEY_0: `url.file://${remote}.insteadOf`,
  GIT_CONFIG_VALUE_0: repository.url,
  GIT_TERMINAL_PROMPT: "0",
  GIT_AUTHOR_NAME: "release check",
  GIT_AUTHOR_EMAIL: "release-check@example.invalid",
  GIT_COMMITTER_NAME: "release check",
  GIT_COMMITTER_EMAIL: "release-check@example.invalid",
};
const git = (...args) => execFileSync("git", args, { cwd: work, env, encoding: "utf8" }).trim();
const expect = (condition, message) => {
  if (!condition) throw new Error(message);
};

const requests = [];
const api = createServer((request, response) => {
  let body = "";
  request.on("data", (chunk) => (body += chunk));
  request.on("end", () => {
    const call = `${request.method} ${request.url.split("?")[0]}`;
    requests.push({ call, body });
    const answers = {
      [`GET /repos/${slug}`]: [200, { full_name: slug, clone_url: repository.url, permissions: { push: true } }],
      [`POST /repos/${slug}/releases`]: [201, { id: 1, html_url: `https://github.com/${slug}/releases/tag/v1.1.0` }],
    };
    const [status, answer] = answers[call] ?? [404, { message: `the fake GitHub API does not know ${call}` }];
    response.writeHead(status, { "content-type": "application/json" });
    response.end(JSON.stringify(answer));
  });
});

const release = (apiUrl) =>
  new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [cli, "--no-ci", "--repository-url", repository.url], {
      cwd: work,
      env: { ...env, GITHUB_TOKEN: "not-a-token", GITHUB_API_URL: apiUrl },
      timeout: TIMEOUT_MS,
    });
    let output = "";
    child.stdout.on("data", (chunk) => (output += chunk));
    child.stderr.on("data", (chunk) => (output += chunk));
    child.on("error", reject);
    child.on("close", (code, signal) => resolve({ code, signal, output }));
  });

try {
  mkdirSync(join(work, dirname(BADGE)), { recursive: true });
  execFileSync("git", ["init", "--quiet", "--bare", "--initial-branch=main", remote], { env });
  git("init", "--quiet", "--initial-branch=main");
  copyFileSync(join(cwd, ".releaserc.json"), join(work, ".releaserc.json"));
  writeFileSync(join(work, BADGE), "{}\n");
  git("add", ".");
  git("commit", "--quiet", "--message", "feat: first release");
  git("tag", "v1.0.0");
  git("commit", "--quiet", "--allow-empty", "--message", "feat: add a feature");
  git("commit", "--quiet", "--allow-empty", "--message", "fix(deps): fix a dependency");
  git("push", "--quiet", "--tags", repository.url, "main");
  // Like the Semantic Release job, which downloads the badge of the same run.
  writeFileSync(join(work, BADGE), '{"message":"100%"}\n');

  await new Promise((resolve) => api.listen(0, "127.0.0.1", resolve));
  const { code, signal, output } = await release(`http://127.0.0.1:${api.address().port}`);
  try {
    expect(code === 0, `semantic-release ended with ${signal ?? `exit code ${code}`}`);

    const created = requests.filter(({ call }) => call === `POST /repos/${slug}/releases`);
    expect(created.length === 1, `expected one GitHub release, got ${created.length}`);
    const { tag_name: tag, body, draft } = JSON.parse(created[0].body);
    expect(tag === "v1.1.0", `the GitHub release is for ${tag}, expected v1.1.0`);
    expect(!draft, "the GitHub release is a draft, which does not start the build workflow");
    expect(body.includes("add a feature") && body.includes("fix a dependency"), `the GitHub release lacks entries:\n${body}`);

    const head = execFileSync("git", ["-C", remote, "log", "-1", "--format=%s", "main"], { env, encoding: "utf8" }).trim();
    expect(head === "chore(release): 1.1.0 [skip ci]", `the last commit on main is "${head}"`);
    const files = execFileSync("git", ["-C", remote, "diff", "--name-only", "main~1", "main"], { env, encoding: "utf8" }).trim();
    expect(files === BADGE, `the release commit changes "${files}", expected ${BADGE}`);
    const tagged = execFileSync("git", ["-C", remote, "rev-parse", "v1.1.0^{commit}", "main"], { env, encoding: "utf8" });
    const [tagCommit, mainCommit] = tagged.trim().split("\n");
    expect(tagCommit === mainCommit, "tag v1.1.0 is not on the release commit");
  } catch (error) {
    console.error(`${output}\nrequests: ${requests.map(({ call }) => call).join(", ")}`);
    throw error;
  }
  console.log(`semantic-release ${version} published v1.1.0: badge commit, tag and GitHub release arrived`);
} finally {
  api.close();
  rmSync(tmp, { recursive: true, force: true });
}
