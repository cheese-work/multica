import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

// CHE-5342: pnpm reads every root `pnpm.patchedDependencies` file during
// `pnpm install`, even when the owning workspace is not in the image. A Dockerfile
// that installs without copying a patch file fails with ENOENT.
const read = (path) => readFileSync(new URL(`../${path}`, import.meta.url), "utf8");
const patchPaths = Object.values(JSON.parse(read("package.json")).pnpm.patchedDependencies);

for (const dockerfile of ["Dockerfile.web", "Dockerfile.docs"]) {
  const text = read(dockerfile);
  // The first stage that runs `pnpm install` is the one that needs the patch files.
  const beforeInstall = text.slice(0, text.indexOf("pnpm install"));
  const copiedDirs = [...beforeInstall.matchAll(/^COPY\s+(\S+)\s+\S+\s*$/gm)].map((m) => m[1]);
  for (const patch of patchPaths) {
    test(`${dockerfile} copies ${patch} before pnpm install`, () => {
      const copied = copiedDirs.some(
        (src) => src === patch || (src.endsWith("/") && patch.startsWith(src)),
      );
      assert.ok(copied, `${dockerfile} does not COPY ${patch} before its first pnpm install`);
    });
  }
}

// CHE-10703: the docs `postinstall` runs fumadocs-mdx, which loads source.config.ts and
// its relative imports. The deps stage must COPY each of them before `pnpm install`.
{
  const text = read("Dockerfile.docs");
  const beforeInstall = text.slice(0, text.indexOf("pnpm install"));
  const copied = [...beforeInstall.matchAll(/^COPY\s+(\S+)\s+\S+\s*$/gm)].map((m) => m[1]);
  const imports = [...read("apps/docs/source.config.ts").matchAll(/from "\.\/([^"]+)"/g)];
  // `@multica/core` is a workspace dep of apps/docs: its package.json must be copied before
  // `pnpm install`, or the install does not link it and `next build` fails on the import.
  test("Dockerfile.docs copies packages/core/package.json before pnpm install", () => {
    assert.ok(
      copied.includes("packages/core/package.json"),
      "Dockerfile.docs does not COPY packages/core/package.json before its first pnpm install",
    );
  });
  for (const [, rel] of imports) {
    const path = `apps/docs/${rel}.ts`;
    test(`Dockerfile.docs copies ${path} before pnpm install`, () => {
      assert.ok(
        copied.some((src) => src === path || (src.endsWith("/") && path.startsWith(src))),
        `Dockerfile.docs does not COPY ${path} before its first pnpm install`,
      );
    });
  }
}

// CHE-10703: the docs build reads workspace inputs outside apps/docs: `proxy.ts` imports
// `@multica/core/ai-traffic`, and `self-hosting-ai.mdx` includes `SELF_HOSTING_AI.md`.
// The builder stage must COPY both, and Dockerfile.docs.dockerignore must not drop them.
{
  const text = read("Dockerfile.docs");
  const builder = text.slice(text.indexOf("AS builder"), text.indexOf("AS runner"));
  const copied = [...builder.matchAll(/^COPY\s+(?!--from)(.+?)\s+\S+\s*$/gm)].flatMap((m) =>
    m[1].split(/\s+/),
  );
  const ignore = read("Dockerfile.docs.dockerignore").split("\n");
  for (const path of ["packages/core/", "SELF_HOSTING_AI.md"]) {
    test(`Dockerfile.docs builder stage copies ${path}`, () => {
      assert.ok(copied.includes(path), `builder stage does not COPY ${path}`);
    });
  }
  test("Dockerfile.docs.dockerignore keeps SELF_HOSTING_AI.md in the build context", () => {
    assert.ok(ignore.includes("*.md"), "expected the *.md rule this test guards");
    assert.ok(
      ignore.indexOf("!SELF_HOSTING_AI.md") > ignore.indexOf("*.md"),
      "SELF_HOSTING_AI.md is excluded by *.md and not re-included after it",
    );
  });
}
