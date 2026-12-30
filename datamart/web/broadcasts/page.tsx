// The broadcasts list (Datamart only).

import React from "react";
import { useNavigate } from "@tanstack/react-router";
import { PlusIcon } from "lucide-react";
import toast from "react-hot-toast/headless";
import { EmptyBlock, Page, PageBody, PageTopbar, Row, SectionBar, TopbarAction } from "@/components/layout/Page";
import { Label, TextInput } from "@/components/ui/field";
import { useWriteGuard } from "@/hooks/usePermission";
import type { AppError } from "@/lib/api/client/normalizeError";
import buildError from "@/lib/helper/buildError";
import { fmtAbsolute } from "@/components/app/contacts/contact-edit/format";
import { useBroadcastDomains, useBroadcasts, useBroadcastsAvailable, useCreateBroadcast, type Broadcast } from "./api";
import { count, pct } from "./format";
import { Button, Dialog, StatusPill, Tabs, Unavailable } from "./parts";

export default function BroadcastsPage() {
    const available = useBroadcastsAvailable();
    return available ? <List /> : <Unavailable />;
}

function List() {
    const navigate = useNavigate();
    const write = useWriteGuard("MANAGE_CAMPAIGNS");
    const list = useBroadcasts();
    const domains = useBroadcastDomains();
    const create = useCreateBroadcast();
    const [open, setOpen] = React.useState(false);
    const [name, setName] = React.useState("");
    const stopped = new Set((domains.data ?? []).filter((d) => d.paused_at).map((d) => d.domain));
    const needsDomain = domains.data?.length === 0;

    async function submit() {
        if (!name.trim() || create.isPending) return;
        try {
            const b = await create.mutateAsync(name);
            setOpen(false);
            setName("");
            void navigate({ to: "/app/broadcasts/$id", params: { id: b.id } });
        } catch (err) {
            toast.error(buildError(err as AppError));
        }
    }

    return (
        <Page>
            <PageTopbar eyebrow="Broadcasts" subtitle="One email to a whole list that asked to hear from you">
                <TopbarAction icon={<PlusIcon className="w-3 h-3" />} onClick={() => write.guard(() => setOpen(true))({})}>
                    New broadcast
                </TopbarAction>
            </PageTopbar>
            <Tabs active="broadcasts" />
            <SectionBar label="Broadcasts" count={list.data?.length ?? 0} />
            <PageBody>
                {list.isLoading ? (
                    <div className="px-5 py-3 space-y-2">
                        {[0, 1, 2].map((i) => (
                            <div key={i} className="h-7 rounded bg-slate-100 animate-pulse" />
                        ))}
                    </div>
                ) : list.isError ? (
                    <EmptyBlock title="Broadcasts could not be loaded" body={buildError(list.error as unknown as AppError)} />
                ) : (list.data ?? []).length === 0 ? (
                    <EmptyBlock
                        title={needsDomain ? "Connect a domain first" : "No broadcasts yet"}
                        body={
                            needsDomain
                                ? "Broadcasts go out from your own domain. Add it, set its DNS records, then write your first email."
                                : "Win back past customers, share an offer or send news. For people who have never heard of you, use campaigns instead."
                        }
                        cta={
                            needsDomain ? (
                                <TopbarAction href="/app/broadcasts/domains">Connect a domain</TopbarAction>
                            ) : (
                                <TopbarAction icon={<PlusIcon className="w-3 h-3" />} onClick={() => write.guard(() => setOpen(true))({})}>
                                    New broadcast
                                </TopbarAction>
                            )
                        }
                    />
                ) : (
                    list.data?.map((b) => <BroadcastRow key={b.id} b={b} stopped={b.status === "sending" && stopped.has(b.domain)} />)
                )}
            </PageBody>

            <Dialog
                open={open}
                onClose={() => setOpen(false)}
                title="New broadcast"
                busy={create.isPending}
                footer={
                    <>
                        <Button onClick={() => setOpen(false)}>Cancel</Button>
                        <Button tone="primary" onClick={() => void submit()} disabled={!name.trim()} busy={create.isPending}>
                            Create draft
                        </Button>
                    </>
                }
            >
                <div>
                    <Label>Name</Label>
                    <TextInput className="w-full"
                        value={name}
                        onChange={setName}
                        autoFocus
                        maxLength={120}
                        placeholder="January win back"
                        onKeyDown={(e) => e.key === "Enter" && void submit()}
                    />
                    <p className="mt-1.5 text-[11px] text-slate-400">Only your team sees this.</p>
                </div>
            </Dialog>
        </Page>
    );
}

function BroadcastRow({ b, stopped }: { b: Broadcast; stopped: boolean }) {
    const s = b.stats;
    const detail =
        b.status === "draft"
            ? b.status_reason || b.subject || "No subject yet"
            : b.status === "scheduled"
              ? `Starts ${b.scheduled_at ? fmtAbsolute(b.scheduled_at) : ""}`
              : `${s.sent.toLocaleString()} of ${count(s.sent + s.queued, "email")} sent from ${b.domain}`;
    return (
        <Row href={`/app/broadcasts/${b.id}`} className="h-12">
            <div className="min-w-0 flex-1">
                <div className="text-[12.5px] font-medium text-slate-900 truncate">{b.name}</div>
                <div className="text-[11px] text-slate-500 truncate">{detail}</div>
            </div>
            {s.sent > 0 && (
                <span className="hidden sm:inline text-[11px] text-slate-500 tabular-nums shrink-0">
                    {pct(s.opened, s.delivered)} opened · {pct(s.clicked, s.delivered)} clicked
                </span>
            )}
            <StatusPill status={b.status} stopped={stopped} />
        </Row>
    );
}
