// Checks commit messages, or a pull request's title and body.
//
//   node check-commit-messages.cjs <base>..<head>   commits pushed in that range
//   node check-commit-messages.cjs --pr             PR_TITLE and PR_BODY (the squash commit)
//   node check-commit-messages.cjs --file <path>    one message, as a commit-msg hook gets it
//
// A subject follows Conventional Commits: type(scope)!: description. No
// message names files kept outside the repository or local review IDs: a
// reader of the history cannot open them.
'use strict'

const { execFileSync } = require('node:child_process')
const { readFileSync } = require('node:fs')

const subject = /^(feat|fix|docs|test|refactor|perf|build|ci|chore|style|revert)(\([a-z0-9._\/,-]+\))?!?: \S/
// The names are split so that this file does not trip the repository's own
// check for local-only names.
const localOnly = new RegExp(
  '\\b(' + ['PL' + 'AN', 'CLA' + 'UDE', 'AGE' + 'NTS'].join('|') + ')\\.md\\b' +
    '|(^|[^\\w./-])(' + ['do' + 'cs', '\\.cla' + 'ude', '\\.age' + 'nts'].join('|') + ')/' +
    '|\\bR\\d+-\\d{2}\\b',
  'm',
)

function check(label, message, { requireSubject = true } = {}) {
  const problems = []
  const first = message.split('\n', 1)[0].trim()
  // Git writes merge and revert subjects itself.
  if (requireSubject && !subject.test(first) && !/^(Merge |Revert ")/.test(first)) {
    problems.push(`subject "${first}" is not "type(scope): description"`)
  }
  const m = message.match(localOnly)
  if (m) problems.push(`mentions "${m[0].trim()}", which readers of the repository cannot see`)
  return problems.map((p) => `${label}: ${p}`)
}

function main(args) {
  const errors = []
  if (args[0] === '--pr') {
    errors.push(...check('PR title', process.env.PR_TITLE ?? ''))
    errors.push(...check('PR body', process.env.PR_BODY ?? '', { requireSubject: false }))
  } else if (args[0] === '--file') {
    const text = readFileSync(args[1], 'utf8').replace(/^#.*\n?/gm, '')
    errors.push(...check('commit message', text))
  } else if (args[0] && args[0].includes('..')) {
    const out = execFileSync('git', ['log', '--no-merges', '--format=%H%n%B%x00', args[0]], { encoding: 'utf8' })
    for (const entry of out.split('\0')) {
      const text = entry.replace(/^\n+/, '')
      if (!text.trim()) continue
      const nl = text.indexOf('\n')
      errors.push(...check(text.slice(0, 12), text.slice(nl + 1)))
    }
  } else {
    console.error('usage: check-commit-messages.cjs <base>..<head> | --pr | --file <path>')
    process.exit(2)
  }
  if (errors.length) {
    for (const e of errors) console.error(e)
    process.exit(1)
  }
}

main(process.argv.slice(2))
