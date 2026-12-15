// Exercise the declarations shipped to TypeScript consumers after the build.
import type { BatchEmail, SendEmail, Sooner } from "sooner-email";

declare const client: Sooner;
const to = "reader@example.com";
const message = { to, subject: "Welcome", text: "Hello" } satisfies SendEmail;
const batch = [
  message,
  { to, subject: "Welcome", html: "<p>Hello</p>" },
  { to, template: { id: "welcome" } },
  { ...message, from: "sender@example.com" },
] as const satisfies readonly BatchEmail[];

client.emails.send(message);
client.emails.sendBatch(batch);

// @ts-expect-error Non-template email still requires a subject.
client.emails.send({ to, text: "Hello" });
// @ts-expect-error Non-template email still requires body content.
client.emails.sendBatch([{ to, subject: "Welcome" }]);
// @ts-expect-error A supplied sender must be a string.
client.emails.send({ ...message, from: 123 });
// @ts-expect-error Attachments are for individual sends.
client.emails.sendBatch([{ ...message, attachments: [] }]);
// @ts-expect-error Batches cannot be scheduled.
client.emails.sendBatch([{ ...message, scheduled_at: "in 1 hour" }]);
