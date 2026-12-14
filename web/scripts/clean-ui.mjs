// Remove what the last build wrote into internal/server/ui, keeping the
// tracked placeholder. vite cannot empty that directory itself: the placeholder
// has to survive, because //go:embed all:ui needs at least one file there in a
// checkout that has never built the console.
import { readdirSync, rmSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

const out = fileURLToPath(new URL('../../internal/server/ui/', import.meta.url))

for (const entry of readdirSync(out)) {
  if (entry === '.gitkeep') continue
  rmSync(join(out, entry), { recursive: true, force: true })
}
