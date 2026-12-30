// Broadcast domains (Datamart only): add a domain, set its DNS records, and
// see what it may send today.

import React from "react";
import { CheckIcon, ChevronDownIcon, CopyIcon, PlusIcon } from "lucide-react";
import toast from "react-hot-toast/headless";
import { EmptyBlock, Page, PageBody, PageTopbar, SectionBar, TopbarAction } from "@/components/layout/Page";
import { Label, TextInput } from "@/components/ui/field";
import { useConfirm } from "@/hooks/context/confirm";
import { useWriteGuard } from "@/hooks/usePermission";
import type { AppError } from "@/lib/api/client/normalizeError";
import buildError from "@/lib/helper/buildError";
import { cn } from "@/lib/utils";
import { useAddDomain, useBroadcastDomains, useBroadcastsAvailable, useDomainAction, useRemoveDomain, type BroadcastDomain, type DnsRecord } from "../api";
import { pct } from "../format";
import { Button, Dialog, Notice, Tabs, Unavailable } from "../parts";

export default function BroadcastDomainsPage() {
    const available = useBroadcastsAvailable();
    return available ? <Domains /> : <Unavailable />;
}

function Domains() {
    const write = useWriteGuard("MANAGE_EMAILS");
    const list = useBroadcastDomains();
    const add = useAddDomain();
    const [open, setOpen] = React.useState(false);
    const [domain, setDomain] = React.useState("");
    const openAdd = () => write.guard(() => setOpen(true))({});

    async function submit() {
        if (!domain.trim() || add.isPending) return;
        try {
            await add.mutateAsync(domain);
            setOpen(false);
            setDomain("");
        } catch (err) {
            toast.error(buildError(err as AppError));
        }
    }

    return (
        <Page>
            <PageTopbar eyebrow="Broadcast domains" subtitle="Where your broadcasts are sent from">
                <TopbarAction icon={<PlusIcon className="w-3 h-3" />} onClick={openAdd}>
                    Add domain
                </TopbarAction>
            </PageTopbar>
            <Tabs active="domains" />
            <SectionBar label="Domains" count={list.data?.length ?? 0} />
            <PageBody>
                {list.isLoading ? (
                    <div className="px-5 py-3 space-y-2">
                        {[0, 1].map((i) => (
                            <div key={i} className="h-10 rounded bg-slate-100 animate-pulse" />
                        ))}
                    </div>
                ) : list.isError ? (
                    <EmptyBlock title="Domains could not be loaded" body={buildError(list.error as unknown as AppError)} />
                ) : (list.data ?? []).length === 0 ? (
                    <EmptyBlock
                        title="No domain yet"
                        body="Add a subdomain such as news.yourcompany.com. Your normal email keeps working as it does today."
                        cta={
                            <TopbarAction icon={<PlusIcon className="w-3 h-3" />} onClick={openAdd}>
                                Add domain
                            </TopbarAction>
                        }
                    />
                ) : (
                    list.data?.map((d) => <DomainCard key={d.id} d={d} />)
                )}
            </PageBody>

            <Dialog
                open={open}
                onClose={() => setOpen(false)}
                title="Add a domain"
                busy={add.isPending}
                footer={
                    <>
                        <Button onClick={() => setOpen(false)}>Cancel</Button>
                        <Button tone="primary" onClick={() => void submit()} disabled={!domain.trim()} busy={add.isPending}>
                            Add domain
                        </Button>
                    </>
                }
            >
                <div>
                    <Label>Domain</Label>
                    <TextInput className="w-full"
                        value={domain}
                        onChange={setDomain}
                        autoFocus
                        placeholder="news.yourcompany.com"
                        onKeyDown={(e) => e.key === "Enter" && void submit()}
                    />
                    <p className="mt-1.5 text-[11px] text-slate-400 leading-relaxed">
                        Use a subdomain. If a broadcast goes badly, your main domain and your team's everyday email are not affected.
                    </p>
                </div>
            </Dialog>
        </Page>
    );
}

const PURPOSE: Record<DnsRecord["purpose"], string> = {
    ownership: "Proves the domain is yours",
    dkim: "Signs your emails (DKIM)",
    spf: "Lets us send for you (SPF)",
    dmarc: "Required by Gmail and Yahoo (DMARC)",
};

function DomainCard({ d }: { d: BroadcastDomain }) {
    const write = useWriteGuard("MANAGE_EMAILS");
    const confirm = useConfirm();
    const act = useDomainAction();
    const remove = useRemoveDomain();
    const [open, setOpen] = React.useState(!d.verified);
    const run = (fn: () => Promise<unknown>, done?: string) =>
        write.guard(async () => {
            try {
                await fn();
                if (done) toast.success(done);
            } catch (err) {
                toast.error(buildError(err as AppError));
            }
        });
    const state = d.paused_at ? "Stopped" : d.verified ? "Ready" : "Waiting for DNS";
    const missing = new Set(d.records.filter((r) => !r.ok).map((r) => r.purpose)).size;

    return (
        <div className="border-b border-slate-200/60">
            <div className="px-5 py-3 flex flex-wrap items-center gap-x-3 gap-y-2">
                <button type="button" onClick={() => setOpen((o) => !o)} aria-expanded={open} className="min-w-0 flex-1 flex items-center gap-2.5 text-left">
                    <ChevronDownIcon className={cn("w-3.5 h-3.5 text-slate-400 shrink-0 transition-transform", !open && "-rotate-90")} />
                    <span className="min-w-0">
                        <span className="block text-[12.5px] font-medium text-slate-900 truncate">{d.domain}</span>
                        <span className="block text-[11px] text-slate-500">
                            {d.verified
                                ? `${d.sent_today.toLocaleString()} of ${d.daily_cap.toLocaleString()} sent in the last 24 hours`
                                : `${missing} of 4 checks still waiting. DNS changes can take an hour or two.`}
                        </span>
                    </span>
                </button>
                <span
                    className={cn(
                        "inline-flex h-5 items-center px-1.5 rounded text-[10px] font-medium border",
                        d.paused_at ? "bg-red-50 text-red-700 border-red-200" : d.verified ? "bg-emerald-50 text-emerald-700 border-emerald-200" : "bg-amber-50 text-amber-700 border-amber-200",
                    )}
                >
                    {state}
                </span>
                {!d.verified && (
                    <Button busy={act.isPending} onClick={() => run(() => act.mutateAsync({ id: d.id, action: "check" }))({})}>
                        Check now
                    </Button>
                )}
            </div>

            {(open || d.paused_at) && (
                <div className="px-5 pb-4 md:pl-11 space-y-3">
                    {d.paused_at && (
                        <Notice tone="red">
                            <p>{d.pause_reason}</p>
                            {d.can_resume ? (
                                <div className="mt-2">
                                    <Button
                                        busy={act.isPending}
                                        onClick={() =>
                                            write.guard(() =>
                                                confirm.show(
                                                    "Have you removed the addresses that bounced or complained, and older contacts who may not remember you? If this happens again, only the Datamart team can turn the domain back on.",
                                                    async () => run(() => act.mutateAsync({ id: d.id, action: "resume" }), `${d.domain} can send again`)({}),
                                                ),
                                            )({})
                                        }
                                    >
                                        The list is cleaned, resume
                                    </Button>
                                </div>
                            ) : (
                                <p className="mt-1">Ask the Datamart team to review the list before this domain sends again.</p>
                            )}
                        </Notice>
                    )}
                    {open && (
                        <>
                            {d.root_domain && !d.verified && (
                                <Notice tone="amber">
                                    This is your main domain. A subdomain such as news.{d.domain} keeps your everyday email safe if a broadcast goes badly.
                                </Notice>
                            )}
                            {!d.verified && (
                                <p className="text-[12px] text-slate-600 leading-relaxed">
                                    Add these records where your domain's DNS is managed, for example Cloudflare or GoDaddy. In Cloudflare, set the CNAME records to DNS only. If your provider adds your domain to each name by itself, leave that part off.
                                </p>
                            )}
                            <div className="rounded-md border border-slate-200 divide-y divide-slate-200/60 overflow-hidden">
                                {d.records.map((r) => (
                                    <RecordRow key={r.type + r.name} r={r} />
                                ))}
                            </div>
                            <div className="flex items-center gap-3">
                                {d.health.sent > 0 && (
                                    <span className="text-[11px] text-slate-500">
                                        Last 7 days: {d.health.sent.toLocaleString()} sent, {pct(d.health.bounced, d.health.sent)} bounced, {pct(d.health.complained, d.health.sent)} marked as spam
                                    </span>
                                )}
                                <span className="ml-auto" />
                                <Button
                                    tone="danger"
                                    onClick={() =>
                                        write.guard(() =>
                                            confirm.show(`Remove ${d.domain}? Broadcasts can no longer be sent from it. You can also delete its DNS records.`, async () =>
                                                run(() => remove.mutateAsync(d.id), `Removed ${d.domain}`)({}),
                                            ),
                                        )({})
                                    }
                                >
                                    Remove
                                </Button>
                            </div>
                        </>
                    )}
                </div>
            )}
        </div>
    );
}

function RecordRow({ r }: { r: DnsRecord }) {
    return (
        <div className="px-3 py-2 grid gap-x-3 gap-y-1 md:grid-cols-[180px_52px_1fr_1fr] items-start text-[11.5px]">
            <span className="flex items-center gap-1.5 text-slate-600">
                <span className={cn("size-3.5 rounded-full inline-flex items-center justify-center shrink-0", r.ok ? "bg-emerald-500 text-white" : "border border-slate-300")} aria-hidden>
                    {r.ok && <CheckIcon className="w-2.5 h-2.5" />}
                </span>
                {PURPOSE[r.purpose]}
                <span className="sr-only">{r.ok ? ", found" : ", not found yet"}</span>
            </span>
            <span className="font-mono text-slate-500">{r.type}</span>
            <Copyable label="name" value={r.name} />
            <Copyable label="value" value={r.value} note={r.priority ? `Priority ${r.priority}` : undefined} />
        </div>
    );
}

function Copyable({ value, label, note }: { value: string; label: string; note?: string }) {
    const [copied, setCopied] = React.useState(false);
    async function copy() {
        try {
            await navigator.clipboard.writeText(value);
            setCopied(true);
            setTimeout(() => setCopied(false), 1500);
        } catch {
            toast.error("Could not copy. Select the text and copy it instead.");
        }
    }
    return (
        <span className="min-w-0 flex items-start gap-1.5">
            <span className="min-w-0 break-all font-mono text-slate-800">
                {value}
                {note && <span className="block font-sans text-[10.5px] text-slate-400">{note}</span>}
            </span>
            <button type="button" onClick={() => void copy()} aria-label={`Copy ${label}`} className="shrink-0 text-slate-400 hover:text-slate-900">
                {copied ? <CheckIcon className="w-3 h-3 text-emerald-600" /> : <CopyIcon className="w-3 h-3" />}
            </button>
        </span>
    );
}
