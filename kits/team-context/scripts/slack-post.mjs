#!/usr/bin/env node
import { text } from 'node:stream/consumers';

const [channel, thread] = process.argv.slice(2);
if (!/^[CG][A-Z0-9]+$/.test(channel ?? '') || (thread && !/^\d+\.\d+$/.test(thread)) || !process.env.SLACK_BOT_TOKEN) {
  console.error('usage: SLACK_BOT_TOKEN=… node slack/post.mjs CHANNEL-ID [THREAD-TS] < message.txt');
  process.exitCode = 2;
} else {
  try {
    const message = (await text(process.stdin)).trim();
    if (!message || message.length > 4000) throw new Error();
    const response = await fetch('https://slack.com/api/chat.postMessage', {
      method: 'POST',
      redirect: 'error',
      signal: AbortSignal.timeout(10_000),
      headers: { Authorization: 'Bearer ' + process.env.SLACK_BOT_TOKEN, 'Content-Type': 'application/json' },
      body: JSON.stringify({ channel, text: message, mrkdwn: false, unfurl_links: false, unfurl_media: false, ...(thread ? { thread_ts: thread } : {}) }),
    });
    const result = await response.json();
    if (!response.ok || !result.ok || !/^\d+\.\d+$/.test(result.ts)) throw new Error();
    console.log(result.ts);
  } catch {
    console.error('Slack post failed. Check bot membership, identity and message length. Verify delivery before retrying.');
    process.exitCode = 1;
  }
}
