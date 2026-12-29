// Installed by agentmux (`agentmux amp plugin install`); edits are overwritten.
// Remove it with `agentmux amp plugin remove`.
//
// When a turn ends in an Amp session agentmux started, this leaves a small
// file naming the thread and when the turn ran. agentmux reads the turn's
// model and tokens later. Nothing from the conversation is read or kept,
// nothing is returned to Amp, and no turn waits for it. In any other Amp
// session it does nothing.

import type { PluginAPI } from '@ampcode/plugin'
import { randomBytes } from 'node:crypto'
import { mkdir, rename, writeFile } from 'node:fs/promises'
import { homedir } from 'node:os'
import { join } from 'node:path'

export const description = 'Tells agentmux when a turn ends, so it can record the model and tokens used.'

export default function (amp: PluginAPI) {
	const instance = process.env.AGENTMUX_AMP_TURNS
	// A dispatched run's launcher already reports the run when it ends.
	if (!instance || process.env.AGENTMUX_USAGE_HOOK) return

	const loaded = new Date().toISOString()
	const ended = new Map<string, string>()

	amp.on('agent.end', (event) => {
		const thread = event.thread.id
		const until = new Date().toISOString()
		// The turn runs from its prompt, of which only the time is read.
		const since = event.messages[0]?.createdAt ?? ended.get(thread) ?? loaded
		ended.set(thread, until)
		void queue({ thread, instance, since, until }).catch(() => {})
	})
}

async function queue(turn: { thread: string; instance: string; since: string; until: string }) {
	const dir = join(homedir(), '.agents', 'local', 'metrics', 'amp-pending')
	await mkdir(dir, { recursive: true, mode: 0o700 })
	const path = join(dir, `${Date.parse(turn.until)}000000-${randomBytes(4).toString('hex')}.json`)
	await writeFile(`${path}.tmp`, JSON.stringify(turn), { mode: 0o600 })
	await rename(`${path}.tmp`, path)
}
