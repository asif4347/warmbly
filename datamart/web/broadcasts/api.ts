// Broadcasts (Datamart only): bulk email to opted-in lists from the
// workspace's own domain. Copied into web/src/app/app/broadcasts by
// datamart/rebrand.py; the server side is datamart/go/broadcast.

import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import Request from "@/lib/api/client/Request";
import { usePermission } from "@/hooks/usePermission";
import { useAppStore } from "@/stores";

export interface DnsRecord {
    purpose: "ownership" | "dkim" | "spf" | "dmarc";
    type: string;
    name: string;
    value: string;
    priority?: number;
    ok: boolean;
}

export interface BroadcastDomain {
    id: string;
    domain: string;
    verified: boolean;
    paused_at: Date | null;
    pause_reason: string;
    can_resume: boolean;
    root_domain: boolean;
    records: DnsRecord[];
    health: { sent: number; bounced: number; complained: number };
    daily_cap: number;
    sent_today: number;
}

export interface BroadcastStats {
    total: number;
    queued: number;
    sent: number;
    delivered: number;
    opened: number;
    clicked: number;
    bounced: number;
    complained: number;
    unsubscribed: number;
    skipped: number;
    failed: number;
}

export type BroadcastStatus = "draft" | "scheduled" | "sending" | "paused" | "done" | "cancelled";

export interface BroadcastDraft {
    name: string;
    domain_id: string | null;
    from_name: string;
    from_local: string;
    reply_to: string;
    subject: string;
    preheader: string;
    body_html: string;
    body_code: boolean;
    footer_address: string;
    track_clicks: boolean;
    segment_ids: string[];
    send_order: "newest" | "field";
    order_field: string;
}

export interface Broadcast extends BroadcastDraft {
    id: string;
    domain: string;
    status: BroadcastStatus;
    status_reason: string;
    permission_source: string;
    scheduled_at: Date | null;
    started_at: Date | null;
    finished_at: Date | null;
    created_at: Date;
    stats: BroadcastStats;
}

export interface Audience {
    matched: number;
    will_send: number;
    unsubscribed: number;
    suppressed: number;
    invalid: number;
    unchecked: number;
    no_date: number;
    needs_check: boolean;
    days: number;
    first_day: number;
    example_date: string;
}

export interface BroadcastRecipient {
    id: string;
    contact_id: string | null;
    email: string;
    status: string;
    reason: string;
    sent_at: Date | null;
}

const call = <T>(method: "GET" | "POST" | "PATCH" | "DELETE", url: string, data?: unknown) =>
    Request<T>({ method, url: `/datamart${url}`, data, authorization: true });

const KEY = ["datamart-broadcasts"] as const;

// Whether this workspace has broadcasts switched on. The sidebar asks on every
// page, so the answer is kept for a while.
export function useBroadcastsAvailable(): boolean {
    const org = useAppStore((s) => s.currentOrganization?.id);
    const canView = usePermission("VIEW_CAMPAIGNS");
    const q = useQuery({
        queryKey: [...KEY, "status", org],
        queryFn: () => call<{ available: boolean }>("GET", "/broadcasts/status"),
        enabled: !!org && canView,
        staleTime: 10 * 60_000,
        retry: false,
    });
    return q.data?.available === true;
}

export function useBroadcasts() {
    return useQuery({
        queryKey: [...KEY, "list"],
        queryFn: async () => (await call<{ data: Broadcast[] }>("GET", "/broadcasts")).data,
        refetchInterval: (q) => (q.state.data?.some((b) => b.status === "sending" || b.status === "scheduled") ? 5_000 : false),
    });
}

export function useBroadcast(id: string) {
    return useQuery({
        queryKey: [...KEY, "one", id],
        queryFn: () => call<Broadcast>("GET", `/broadcasts/${id}`),
        refetchInterval: (q) => (q.state.data && q.state.data.status !== "draft" && q.state.data.status !== "cancelled" ? 4_000 : false),
    });
}

// live keeps today's count fresh next to a broadcast that is sending.
export function useBroadcastDomains(live = false) {
    return useQuery({
        queryKey: [...KEY, "domains"],
        queryFn: async () => (await call<{ data: BroadcastDomain[] }>("GET", "/broadcast-domains")).data,
        refetchInterval: (q) => (live ? 5_000 : q.state.data?.some((d) => !d.verified) ? 15_000 : 60_000),
    });
}

export function useAudience(id: string, stamp: string, enabled: boolean) {
    return useQuery({
        queryKey: [...KEY, "audience", id, stamp],
        queryFn: () => call<Audience>("GET", `/broadcasts/${id}/audience`),
        enabled,
        staleTime: 30_000,
    });
}

export function useRecipients(id: string, filter: string, live: boolean) {
    return useInfiniteQuery({
        queryKey: [...KEY, "recipients", id, filter],
        initialPageParam: "",
        queryFn: ({ pageParam }) =>
            call<{ data: BroadcastRecipient[]; pagination: { next_cursor: string; has_more: boolean } }>(
                "GET",
                `/broadcasts/${id}/recipients?filter=${filter}${pageParam ? `&cursor=${pageParam}` : ""}`,
            ),
        getNextPageParam: (last) => (last.pagination.has_more ? last.pagination.next_cursor : undefined),
        refetchInterval: live ? 8_000 : false,
    });
}

function useChange<TIn, TOut>(fn: (input: TIn) => Promise<TOut>) {
    const qc = useQueryClient();
    return useMutation({ mutationFn: fn, onSettled: () => qc.invalidateQueries({ queryKey: KEY }) });
}

export const useCreateBroadcast = () => useChange((name: string) => call<Broadcast>("POST", "/broadcasts", { name }));

// Saving a draft writes the answer straight into the cache instead of
// refetching, so typing is never overwritten by an older copy.
export function useSaveBroadcast(id: string) {
    const qc = useQueryClient();
    return useMutation({
        mutationFn: (patch: Partial<BroadcastDraft>) => call<Broadcast>("PATCH", `/broadcasts/${id}`, patch),
        onSuccess: (b) => {
            qc.setQueryData([...KEY, "one", id], b);
            void qc.invalidateQueries({ queryKey: [...KEY, "list"] });
        },
    });
}

export const useDeleteBroadcast = () => useChange((id: string) => call<{ ok: boolean }>("DELETE", `/broadcasts/${id}`));

export const useStartBroadcast = (id: string) =>
    useChange((input: { permission: boolean; source: string; scheduled_at?: string }) => call<Broadcast>("POST", `/broadcasts/${id}/start`, input));

export const useTestBroadcast = (id: string) => useMutation({ mutationFn: () => call<{ sent_to: string }>("POST", `/broadcasts/${id}/test`) });

export const useBroadcastAction = (id: string) =>
    useChange((action: "pause" | "resume" | "cancel" | "unschedule") => call<Broadcast>("POST", `/broadcasts/${id}/${action}`));

export const useAddDomain = () => useChange((domain: string) => call<BroadcastDomain>("POST", "/broadcast-domains", { domain }));

export const useDomainAction = () =>
    useChange(({ id, action }: { id: string; action: "check" | "resume" }) => call<BroadcastDomain>("POST", `/broadcast-domains/${id}/${action}`));

export const useRemoveDomain = () => useChange((id: string) => call<{ ok: boolean }>("DELETE", `/broadcast-domains/${id}`));
