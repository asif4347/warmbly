// One broadcast (Datamart only): the editor while it is a draft, live results
// once it is on its way.

import React from "react";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { ArrowLeftIcon } from "lucide-react";
import toast from "react-hot-toast/headless";
import { EmptyBlock, Page, PageBody, PageTopbar, Stat, StatStrip } from "@/components/layout/Page";
import { Label, TextInput } from "@/components/ui/field";
import { Checkbox } from "@/components/ui/checkbox";
import { SelectMenu } from "@/components/ui/select-menu";
import { DateTimePicker } from "@/components/ui/DateTimePicker";
import ScrollStrip from "@/components/ui/scroll-strip";
import { SegmentMultiPicker } from "@/components/app/segments/SegmentPickers";
import { Toggle } from "@/components/app/campaigns/preferences/components/CampaignPreferenceBoolBox";
import EmailContentEditor from "@/components/app/campaigns/sequences/EmailContentEditor";
import useCustomFieldKeys from "@/lib/api/hooks/app/contacts/useCustomFieldKeys";
import { useConfirm } from "@/hooks/context/confirm";
import { usePermission, useWriteGuard } from "@/hooks/usePermission";
import type { AppError } from "@/lib/api/client/normalizeError";
import buildError from "@/lib/helper/buildError";
import { fmtAbsolute } from "@/components/app/contacts/contact-edit/format";
import { cn } from "@/lib/utils";
import {
    useAudience,
    useBroadcast,
    useBroadcastAction,
    useBroadcastDomains,
    useBroadcastsAvailable,
    useDeleteBroadcast,
    useRecipients,
    useSaveBroadcast,
    useStartBroadcast,
    useTestBroadcast,
    type Audience,
    type Broadcast,
    type BroadcastDraft,
} from "../api";
import { count, pct } from "../format";
import { Button, Dialog, Notice, StatusPill, Unavailable } from "../parts";

export default function BroadcastPage() {
    const { id } = useParams({ from: "/app/broadcasts/$id" });
    const available = useBroadcastsAvailable();
    const q = useBroadcast(id);
    if (!available && !q.data) return <Unavailable />;
    if (!q.data) {
        return (
            <Page>
                <PageTopbar eyebrow="Broadcast" />
                <PageBody>
                    {q.isError ? (
                        <EmptyBlock title="This broadcast could not be opened" body={buildError(q.error as unknown as AppError)} />
                    ) : (
                        <div className="p-5 space-y-3">
                            <div className="h-7 w-1/3 rounded bg-slate-100 animate-pulse" />
                            <div className="h-40 rounded bg-slate-100 animate-pulse" />
                        </div>
                    )}
                </PageBody>
            </Page>
        );
    }
    return q.data.status === "draft" ? <Editor key={id} b={q.data} /> : <Report b={q.data} />;
}

function BackLink() {
    return (
        <Link to="/app/broadcasts" className="inline-flex items-center gap-1 text-[11.5px] text-slate-500 hover:text-slate-900">
            <ArrowLeftIcon className="w-3 h-3" /> Broadcasts
        </Link>
    );
}

const FIELDS = [
    "name", "domain_id", "from_name", "from_local", "reply_to", "subject", "preheader", "body_html", "body_code",
    "footer_address", "track_clicks", "segment_ids", "send_order", "order_field",
] as const satisfies readonly (keyof BroadcastDraft)[];

const pick = (b: BroadcastDraft): BroadcastDraft => Object.fromEntries(FIELDS.map((k) => [k, b[k]])) as unknown as BroadcastDraft;

// Saves what changed a moment after typing stops. A refused value (half an
// email address, say) stays on screen with the reason until it is right.
function useDraft(b: Broadcast) {
    const save = useSaveBroadcast(b.id);
    const [draft, setDraft] = React.useState(() => pick(b));
    const [error, setError] = React.useState<string | null>(null);
    const saved = React.useRef(pick(b));
    const latest = React.useRef(draft);
    latest.current = draft;
    const inFlight = React.useRef<Promise<boolean> | null>(null);
    const dirty = JSON.stringify(draft) !== JSON.stringify(saved.current);

    const { mutateAsync } = save;
    const flush = React.useCallback(async (): Promise<boolean> => {
        if (inFlight.current) await inFlight.current;
        const now = latest.current;
        const patch = Object.fromEntries(
            FIELDS.filter((k) => JSON.stringify(now[k]) !== JSON.stringify(saved.current[k])).map((k) => [k, now[k]]),
        ) as Partial<BroadcastDraft>;
        if (patch.domain_id === null) delete patch.domain_id;
        if (Object.keys(patch).length === 0) return true;
        inFlight.current = (async () => {
            try {
                await mutateAsync(patch);
                saved.current = { ...saved.current, ...patch };
                setError(null);
                return true;
            } catch (err) {
                setError(buildError(err as AppError));
                return false;
            } finally {
                inFlight.current = null;
            }
        })();
        return inFlight.current;
    }, [mutateAsync]);

    React.useEffect(() => {
        if (!dirty) return;
        const t = setTimeout(() => void flush(), 1200);
        return () => clearTimeout(t);
    }, [draft, dirty, flush]);

    // Leaving the page within that moment still saves.
    React.useEffect(() => () => void flush(), [flush]);

    return {
        draft,
        set: (patch: Partial<BroadcastDraft>) => setDraft((d) => ({ ...d, ...patch })),
        flush,
        state: error ? `Not saved: ${error}` : dirty || save.isPending ? "Saving…" : "Saved",
        failed: error !== null,
    };
}

function Section({ title, hint, children }: { title: string; hint?: string; children: React.ReactNode }) {
    return (
        <section className="px-5 py-5 border-b border-slate-200/60 grid gap-x-8 gap-y-3 lg:grid-cols-[200px_minmax(0,1fr)]">
            <div>
                <h2 className="text-[12.5px] font-medium text-slate-900">{title}</h2>
                {hint && <p className="mt-1 text-[11.5px] text-slate-500 leading-relaxed">{hint}</p>}
            </div>
            <div className="min-w-0 max-w-3xl space-y-3">{children}</div>
        </section>
    );
}

function Editor({ b }: { b: Broadcast }) {
    const navigate = useNavigate();
    const confirm = useConfirm();
    const canEdit = usePermission("MANAGE_CAMPAIGNS");
    const sendGuard = useWriteGuard("SEND_CAMPAIGNS");
    const editGuard = useWriteGuard("MANAGE_CAMPAIGNS");
    const domains = useBroadcastDomains();
    const fields = useCustomFieldKeys();
    const remove = useDeleteBroadcast();
    const test = useTestBroadcast(b.id);
    const { draft, set, flush, state, failed } = useDraft(b);
    const [launching, setLaunching] = React.useState(false);

    const domain = domains.data?.find((d) => d.id === draft.domain_id);
    // The count only depends on these, and only on what has been saved.
    const stamp = JSON.stringify([b.segment_ids, b.send_order, b.order_field, b.domain_id]);
    const audience = useAudience(b.id, stamp, b.segment_ids.length > 0);

    async function sendTest() {
        if (!(await flush())) return;
        try {
            const res = await test.mutateAsync();
            toast.success(`Test sent to ${res.sent_to}`);
        } catch (err) {
            toast.error(buildError(err as AppError));
        }
    }

    return (
        <Page>
            <PageTopbar eyebrow="Broadcast" subtitle={draft.name}>
                <span className={cn("text-[11px] max-w-64 truncate", failed ? "text-red-600" : "text-slate-400")} title={state} role="status">
                    {state}
                </span>
                <Button onClick={() => sendGuard.guard(() => void sendTest())({})} busy={test.isPending}>
                    Send me a test
                </Button>
                <Button tone="primary" onClick={() => sendGuard.guard(async () => ((await flush()) ? setLaunching(true) : undefined))({})}>
                    Review and send
                </Button>
            </PageTopbar>
            <PageBody>
                <div className="px-5 pt-3">
                    <BackLink />
                </div>
                {b.status_reason && (
                    <div className="px-5 pt-3">
                        <Notice tone="amber">{b.status_reason}</Notice>
                    </div>
                )}
                <fieldset disabled={!canEdit} className="min-w-0">
                    <Section title="Name" hint="Only your team sees this.">
                        <TextInput className="w-full" value={draft.name} onChange={(name) => set({ name })} maxLength={120} />
                    </Section>

                    <Section title="From" hint="Who the email is from, and where replies go.">
                        <div className="grid gap-3 sm:grid-cols-2">
                            <div>
                                <Label>Name</Label>
                                <TextInput className="w-full" value={draft.from_name} onChange={(from_name) => set({ from_name })} placeholder="Hannah at Acme" />
                            </div>
                            <div>
                                <Label>Replies go to</Label>
                                <TextInput className="w-full" value={draft.reply_to} onChange={(reply_to) => set({ reply_to })} placeholder="hannah@acme.com" />
                            </div>
                            <div>
                                <Label>Address</Label>
                                <TextInput className="w-full" value={draft.from_local} onChange={(from_local) => set({ from_local })} placeholder="hello" />
                            </div>
                            <div>
                                <Label>Domain</Label>
                                <SelectMenu
                                    fullWidth
                                    aria-label="Domain"
                                    value={draft.domain_id ?? ""}
                                    onChange={(domain_id) => set({ domain_id })}
                                    placeholder="Pick a domain"
                                    options={(domains.data ?? []).map((d) => ({
                                        value: d.id,
                                        label: `@${d.domain}${d.paused_at ? " (stopped)" : d.verified ? "" : " (waiting for DNS)"}`,
                                    }))}
                                />
                            </div>
                        </div>
                        <p className="text-[11px] text-slate-400">Reply to a mailbox connected here, and the answers show up in your Inbox.</p>
                        {domains.data?.length === 0 && (
                            <Notice tone="amber">
                                You need a domain first.{" "}
                                <Link to="/app/broadcasts/domains" className="font-medium underline underline-offset-2">
                                    Add one
                                </Link>
                            </Notice>
                        )}
                        {domain?.paused_at && <Notice tone="red">{domain.pause_reason}</Notice>}
                    </Section>

                    <Section title="To" hint="Pick segments of people who agreed to hear from you: past customers and sign-ups.">
                        <SegmentMultiPicker value={draft.segment_ids} onChange={(segment_ids) => set({ segment_ids })} />
                        <div className="grid gap-3 sm:grid-cols-2">
                            <div>
                                <Label>Who gets it first</Label>
                                <SelectMenu
                                    fullWidth
                                    aria-label="Who gets it first"
                                    value={draft.send_order}
                                    onChange={(v) => set({ send_order: v as BroadcastDraft["send_order"] })}
                                    options={[
                                        { value: "newest", label: "Newest contacts here" },
                                        { value: "field", label: "Most recent purchase or sign-up" },
                                    ]}
                                />
                            </div>
                            {draft.send_order === "field" && (
                                <div>
                                    <Label>Field with that date</Label>
                                    <SelectMenu
                                        fullWidth
                                        aria-label="Field with that date"
                                        value={draft.order_field}
                                        onChange={(order_field) => set({ order_field })}
                                        placeholder="Pick a custom field"
                                        options={(fields.data ?? []).map((k) => ({ value: k, label: k }))}
                                    />
                                </div>
                            )}
                        </div>
                        <p className="text-[11px] text-slate-400 leading-relaxed">
                            People who bought or signed up recently remember you, so they should get it first. Dates can be 2025-11-30 or 11/30/2025.
                        </p>
                        {audience.data && <AudienceSummary a={audience.data} ordered={b.send_order === "field"} />}
                    </Section>

                    <Section title="Email" hint="Your postal address and an unsubscribe link are added at the bottom for you.">
                        <EmailContentEditor
                            subject={draft.subject}
                            onSubjectChange={(subject) => set({ subject })}
                            bodyHtml={draft.body_html}
                            onBodyChange={(body_html) => set({ body_html })}
                            bodyCode={draft.body_code}
                            onBodyCodeChange={(body_code) => set({ body_code })}
                            subjectPlaceholder="{{.FirstName}}, it has been a while"
                            bodyPlaceholder="Hi {{.FirstName}}, …"
                        />
                        <div>
                            <Label>Preview text</Label>
                            <TextInput className="w-full"
                                value={draft.preheader}
                                onChange={(preheader) => set({ preheader })}
                                maxLength={300}
                                placeholder="The line people see next to the subject"
                            />
                        </div>
                        <div>
                            <Label>Your postal address</Label>
                            <TextInput className="w-full"
                                value={draft.footer_address}
                                onChange={(footer_address) => set({ footer_address })}
                                maxLength={300}
                                placeholder="Acme Realty, 1 Main St, Austin, TX 78701"
                            />
                            <p className="mt-1.5 text-[11px] text-slate-400">The law requires one in marketing emails.</p>
                        </div>
                        <div className="flex items-center gap-3">
                            <Toggle value={draft.track_clicks} onChange={(track_clicks) => set({ track_clicks })} ariaLabel="Count link clicks" />
                            <span className="text-[12px] text-slate-700">Count link clicks</span>
                        </div>
                    </Section>
                </fieldset>
                <div className="px-5 py-4 flex justify-end">
                    <Button
                        tone="danger"
                        busy={remove.isPending}
                        onClick={() =>
                            editGuard.guard(() =>
                                confirm.show(`Delete the draft "${b.name}"?`, async () => {
                                    try {
                                        await remove.mutateAsync(b.id);
                                        void navigate({ to: "/app/broadcasts" });
                                    } catch (err) {
                                        toast.error(buildError(err as AppError));
                                    }
                                }),
                            )({})
                        }
                    >
                        Delete draft
                    </Button>
                </div>
            </PageBody>
            <LaunchDialog b={b} open={launching} onClose={() => setLaunching(false)} audience={audience.data} />
        </Page>
    );
}

function AudienceSummary({ a, ordered }: { a: Audience; ordered: boolean }) {
    const left = [
        a.unsubscribed > 0 && `${a.unsubscribed.toLocaleString()} unsubscribed`,
        a.suppressed > 0 && `${a.suppressed.toLocaleString()} on the suppression list`,
        a.invalid > 0 && `${a.invalid.toLocaleString()} with a dead address`,
    ].filter(Boolean);
    return (
        <div className="space-y-2">
            <Notice tone="slate">
                <span className="font-medium text-slate-900">{count(a.will_send, "person", "people")} will get this.</span>
                {left.length > 0 && <> Left out: {left.join(", ")}.</>}
                {a.will_send > 0 && (
                    <>
                        {" "}
                        {a.days <= 1
                            ? "It can all go out today."
                            : `Up to ${a.first_day.toLocaleString()} go out in the first 24 hours, and the daily number grows while results stay good: about ${a.days} days in all.`}
                    </>
                )}
            </Notice>
            {ordered && a.no_date > 0 && (
                <Notice tone="amber">
                    {count(a.no_date, "person has", "people have")} no date we can read in that field. They get it last.
                </Notice>
            )}
            {a.needs_check && (
                <Notice tone="red">
                    {a.unchecked.toLocaleString()} of these addresses have not been checked, so this cannot be sent yet. Old lists have many dead addresses, and too many bounces stop your
                    domain. Ask the Datamart team if you need help.
                </Notice>
            )}
        </div>
    );
}

function LaunchDialog({ b, open, onClose, audience }: { b: Broadcast; open: boolean; onClose: () => void; audience?: Audience }) {
    const start = useStartBroadcast(b.id);
    const [permission, setPermission] = React.useState(false);
    const [source, setSource] = React.useState("");
    const [later, setLater] = React.useState(false);
    const [at, setAt] = React.useState("");
    const when = later && at ? new Date(at) : null;
    const missing = audience?.needs_check || !permission || source.trim().length < 5 || (later && (!when || when.getTime() < Date.now()));

    async function submit() {
        try {
            const res = await start.mutateAsync({ permission, source, scheduled_at: when?.toISOString() });
            toast.success(res.status === "scheduled" ? "Broadcast scheduled" : "Broadcast is sending");
            onClose();
        } catch (err) {
            toast.error(buildError(err as AppError));
        }
    }

    return (
        <Dialog
            open={open}
            onClose={onClose}
            title="Review and send"
            busy={start.isPending}
            footer={
                <>
                    <Button onClick={onClose}>Back</Button>
                    <Button tone="primary" onClick={() => void submit()} disabled={missing} busy={start.isPending}>
                        {later ? "Schedule" : `Send to ${count(audience?.will_send ?? 0, "person", "people")}`}
                    </Button>
                </>
            }
        >
            <dl className="text-[12px] grid grid-cols-[72px_minmax(0,1fr)] gap-y-1.5">
                <dt className="text-slate-400">From</dt>
                <dd className="text-slate-900 truncate">
                    {b.from_name || "No name yet"} {b.domain && `<${b.from_local}@${b.domain}>`}
                </dd>
                <dt className="text-slate-400">Subject</dt>
                <dd className="text-slate-900 truncate">{b.subject || "No subject yet"}</dd>
            </dl>
            {audience ? <AudienceSummary a={audience} ordered={b.send_order === "field"} /> : <Notice tone="amber">Pick at least one segment to send to.</Notice>}

            <div>
                <Label>When</Label>
                <div className="flex flex-wrap items-center gap-2">
                    <SelectMenu
                        aria-label="When"
                        value={later ? "later" : "now"}
                        onChange={(v) => setLater(v === "later")}
                        options={[
                            { value: "now", label: "Start now" },
                            { value: "later", label: "Pick a time" },
                        ]}
                    />
                    {later && <DateTimePicker value={at} onChange={setAt} />}
                </div>
                {later && when && when.getTime() < Date.now() && <p className="mt-1.5 text-[11px] text-red-600">Pick a time in the future.</p>}
            </div>

            <div className="space-y-2.5">
                <label className="flex items-start gap-2.5 text-[12px] text-slate-700 leading-relaxed">
                    <Checkbox tone="slate" checked={permission} onChange={(e) => setPermission(e.target.checked)} className="mt-0.5" />
                    Everyone on this list agreed to get marketing emails from us. It is not a bought, rented or scraped list.
                </label>
                <div>
                    <Label>Where did these people sign up?</Label>
                    <TextInput className="w-full" value={source} onChange={setSource} maxLength={500} placeholder="Past clients since 2021, and our website's newsletter form" />
                    <p className="mt-1.5 text-[11px] text-slate-400">We keep this answer in case the email service asks.</p>
                </div>
            </div>
        </Dialog>
    );
}

const FILTERS = [
    ["sent", "Sent"],
    ["queued", "Waiting"],
    ["opened", "Opened"],
    ["clicked", "Clicked"],
    ["unsubscribed", "Unsubscribed"],
    ["bounced", "Bounced"],
    ["complained", "Spam reports"],
    ["skipped", "Left out"],
    ["failed", "Failed"],
] as const;

type Filter = (typeof FILTERS)[number][0];

function Report({ b }: { b: Broadcast }) {
    const confirm = useConfirm();
    const send = useWriteGuard("SEND_CAMPAIGNS");
    const act = useBroadcastAction(b.id);
    const domains = useBroadcastDomains(b.status === "sending");
    const [filter, setFilter] = React.useState<Filter>("sent");
    const live = b.status === "sending";
    const rows = useRecipients(b.id, filter, live);
    const s = b.stats;
    const domain = domains.data?.find((d) => d.id === b.domain_id);
    const stopped = live && !!domain?.paused_at;
    const dayFull = live && !stopped && !!domain && s.queued > 0 && domain.sent_today >= domain.daily_cap;

    const run = (action: "pause" | "resume" | "cancel" | "unschedule") =>
        send.guard(async () => {
            try {
                await act.mutateAsync(action);
            } catch (err) {
                toast.error(buildError(err as AppError));
            }
        });
    const askCancel = send.guard(() =>
        confirm.show(
            b.status === "scheduled"
                ? "Cancel this broadcast? It will not be sent, and it cannot be started again."
                : `Stop for good? ${count(s.queued, "person", "people")} still waiting will never get this email.`,
            async () => run("cancel")({}),
        ),
    );
    const list = rows.data?.pages.flatMap((p) => p.data) ?? [];

    return (
        <Page>
            <PageTopbar eyebrow="Broadcast" subtitle={b.name}>
                <StatusPill status={b.status} stopped={stopped} />
                {b.status === "sending" && <Button onClick={() => run("pause")({})} busy={act.isPending}>Pause</Button>}
                {b.status === "paused" && <Button tone="primary" onClick={() => run("resume")({})} busy={act.isPending}>Resume</Button>}
                {b.status === "scheduled" && <Button onClick={() => run("unschedule")({})} busy={act.isPending}>Edit</Button>}
                {(b.status === "sending" || b.status === "paused" || b.status === "scheduled") && (
                    <Button tone="danger" onClick={() => askCancel({})} disabled={act.isPending}>
                        Cancel
                    </Button>
                )}
            </PageTopbar>
            <PageBody>
                <div className="px-5 py-3 space-y-3 border-b border-slate-200/60">
                    <BackLink />
                    {b.status_reason && <Notice tone="amber">{b.status_reason}</Notice>}
                    {stopped && (
                        <Notice tone="red">
                            {domain?.pause_reason}{" "}
                            <Link to="/app/broadcasts/domains" className="font-medium underline underline-offset-2">
                                Open the domain
                            </Link>
                        </Notice>
                    )}
                    {dayFull && domain && (
                        <Notice tone="slate">
                            {domain.domain} has sent its {domain.daily_cap.toLocaleString()} emails for the last 24 hours. The rest continues by itself, and the daily number grows while results stay
                            good.
                        </Notice>
                    )}
                    {b.status === "scheduled" && b.scheduled_at && <Notice tone="slate">Starts {fmtAbsolute(b.scheduled_at)}. The list is read at that moment.</Notice>}
                    <p className="text-[11.5px] text-slate-500 truncate">
                        {b.subject} · from {b.from_local}@{b.domain}
                    </p>
                </div>
                {b.status !== "scheduled" && (
                    <>
                        <StatStrip cols={6}>
                            <Stat label="Sent" value={s.sent} sub={s.queued > 0 ? `${s.queued.toLocaleString()} waiting` : "all done"} accent={live && !stopped && !dayFull} />
                            <Stat label="Delivered" value={pct(s.delivered, s.sent)} sub={s.delivered.toLocaleString()} />
                            <Stat label="Opened" value={pct(s.opened, s.delivered)} sub={s.opened.toLocaleString()} />
                            <Stat label="Clicked" value={pct(s.clicked, s.delivered)} sub={s.clicked.toLocaleString()} />
                            <Stat label="Unsubscribed" value={pct(s.unsubscribed, s.delivered)} sub={s.unsubscribed.toLocaleString()} />
                            <Stat label="Bounced" value={pct(s.bounced, s.sent)} sub={`${s.bounced.toLocaleString()}, ${count(s.complained, "spam report")}`} last />
                        </StatStrip>
                        <ScrollStrip className="px-3 flex items-center gap-1 border-b border-slate-200">
                            {FILTERS.map(([key, label]) => (
                                <button
                                    key={key}
                                    type="button"
                                    data-active={filter === key || undefined}
                                    onClick={() => setFilter(key)}
                                    className={cn(
                                        "relative h-10 px-2.5 inline-flex items-center text-[12.5px] whitespace-nowrap",
                                        filter === key ? "text-slate-900 font-medium" : "text-slate-500 hover:text-slate-900",
                                    )}
                                >
                                    {label}
                                    {filter === key && <span className="absolute inset-x-2 bottom-0 h-0.5 bg-sky-600" />}
                                </button>
                            ))}
                        </ScrollStrip>
                        {rows.isLoading ? (
                            <div className="px-5 py-3 space-y-2">
                                {[0, 1, 2].map((i) => (
                                    <div key={i} className="h-6 rounded bg-slate-100 animate-pulse" />
                                ))}
                            </div>
                        ) : list.length === 0 ? (
                            <EmptyBlock title="Nobody here" />
                        ) : (
                            <>
                                {list.map((r) => (
                                    <div key={r.id} className="h-9 px-5 flex items-center gap-3 border-b border-slate-200/60 text-[12px]">
                                        <span className="min-w-0 flex-1 truncate text-slate-900">{r.email}</span>
                                        {r.reason && (
                                            <span className="min-w-0 max-w-[50%] truncate text-slate-500" title={r.reason}>
                                                {r.reason}
                                            </span>
                                        )}
                                        <span className="hidden sm:inline text-[11px] text-slate-400 tabular-nums shrink-0">{r.sent_at ? fmtAbsolute(r.sent_at) : ""}</span>
                                    </div>
                                ))}
                                {rows.hasNextPage && (
                                    <div className="px-5 py-3">
                                        <Button onClick={() => void rows.fetchNextPage()} busy={rows.isFetchingNextPage}>
                                            Load more
                                        </Button>
                                    </div>
                                )}
                            </>
                        )}
                    </>
                )}
            </PageBody>
        </Page>
    );
}
