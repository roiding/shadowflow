import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import path from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import ts from 'typescript'

// Transpiles src TS modules into a temp dir under frontend/scripts/ so bare
// npm imports resolve; data: URL imports cannot resolve node_modules.
export function compileModules(specs) {
  const dir = mkdtempSync(path.join(fileURLToPath(new URL('../', import.meta.url)), '.compile-'))
  const queue = specs.map((spec) => fileURLToPath(spec))
  const nameByPath = new Map()
  const usedNames = new Set()
  const assignName = (filePath) => {
    if (nameByPath.has(filePath)) return nameByPath.get(filePath)
    const base = path.basename(filePath).replace(/\.tsx?$/, '')
    let candidate = base
    let suffix = 2
    while (usedNames.has(candidate)) {
      candidate = `${base}_${suffix++}`
    }
    usedNames.add(candidate)
    nameByPath.set(filePath, candidate)
    return candidate
  }
  queue.forEach(assignName)
  const urls = {}
  try {
    for (let index = 0; index < queue.length; index++) {
      const filePath = queue[index]
      const moduleName = assignName(filePath)
      const compiled = ts.transpileModule(readFileSync(filePath, 'utf8'), {
        compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
      }).outputText
      const rewritten = compiled.replace(/from\s+(['"])(\.\.?\/[^'"]+)\1/g, (full, quote, specifier) => {
        const baseResolved = path.resolve(path.dirname(filePath), specifier)
        const candidates = [baseResolved, `${baseResolved}.ts`, `${baseResolved}.tsx`]
        const target = candidates.find((candidate) => existsSync(candidate))
        if (!target) return full
        if (!nameByPath.has(target)) {
          assignName(target)
          queue.push(target)
        }
        return `from ${quote}./${assignName(target)}.mjs${quote}`
      })
      const file = path.join(dir, `${moduleName}.mjs`)
      writeFileSync(file, rewritten)
      urls[moduleName] = pathToFileURL(file).href
    }
  } catch (error) {
    rmSync(dir, { recursive: true, force: true })
    throw error
  }
  return { urls, cleanup: () => rmSync(dir, { recursive: true, force: true }) }
}
