import React from "react";
import { AnimatePresence, motion } from "framer-motion";
import { Link } from "@tanstack/react-router";
import { XIcon } from "lucide-react";
import { cn } from "@/lib/utils";
import { EmptyBlock, Page, PageBody, PageTopbar } from "@/components/layout/Page";
import type { BroadcastStatus } from "./api";

const STATUS: Record<BroadcastStatus, { label: string; cls: string }> = {
    draft: { label: "Draft", cls: "bg-slate-100 text-slate-600 border-slate-200" },
    scheduled: { label: "Scheduled", cls: "bg-sky-50 text-sky-700 border-sky-200" },
    sending: { label: "Sending", cls: "bg-emerald-50 text-emerald-700 border-emerald-200" },
    paused: { label: "Paused", cls: "bg-amber-50 text-amber-700 border-amber-200" },
    done: { label: "Sent", cls: "bg-slate-100 text-slate-600 border-slate-200" },
    cancelled: { label: "Cancelled", cls: "bg-slate-100 text-slate-500 border-slate-200" },
};

export function StatusPill({ status, stopped = false }: { status: BroadcastStatus; stopped?: boolean }) {
    const s = stopped ? { label: "Stopped", cls: "bg-red-50 text-red-700 border-red-200" } : STATUS[status];
    return <span className={cn("inline-flex h-5 items-center px-1.5 rounded text-[10px] font-medium border shrink-0", s.cls)}>{s.label}</span>;
}

export function Tabs({ active }: { active: "broadcasts" | "domains" }) {
    const tab = (on: boolean) =>
        cn("relative h-10 px-2.5 inline-flex items-center text-[12.5px]", on ? "text-slate-900 font-medium" : "text-slate-500 hover:text-slate-900");
    return (
        <div className="shrink-0 px-3 flex items-center gap-1 border-b border-slate-200">
            <Link to="/app/broadcasts" className={tab(active === "broadcasts")}>
                Broadcasts
                {active === "broadcasts" && <span className="absolute inset-x-2 bottom-0 h-0.5 bg-sky-600" />}
            </Link>
            <Link to="/app/broadcasts/domains" className={tab(active === "domains")}>
                Domains
                {active === "domains" && <span className="absolute inset-x-2 bottom-0 h-0.5 bg-sky-600" />}
            </Link>
        </div>
    );
}

export function Unavailable() {
    return (
        <Page>
            <PageTopbar eyebrow="Broadcasts" />
            <PageBody>
                <EmptyBlock title="Broadcasts are not switched on" body="Ask the Datamart team to turn them on for this workspace." />
            </PageBody>
        </Page>
    );
}

export function Notice({ tone, children }: { tone: "amber" | "red" | "slate"; children: React.ReactNode }) {
    const cls = {
        amber: "bg-amber-50 border-amber-200 text-amber-900",
        red: "bg-red-50 border-red-200 text-red-900",
        slate: "bg-slate-50 border-slate-200 text-slate-700",
    }[tone];
    return <div className={cn("rounded-md border px-3 py-2 text-[12px] leading-relaxed", cls)}>{children}</div>;
}

export function Button({
    children,
    onClick,
    tone = "ghost",
    disabled,
    busy,
}: {
    children: React.ReactNode;
    onClick: () => void;
    tone?: "primary" | "ghost" | "danger";
    disabled?: boolean;
    busy?: boolean;
}) {
    return (
        <button
            type="button"
            onClick={onClick}
            disabled={disabled || busy}
            className={cn(
                "h-7 px-2.5 rounded-md inline-flex items-center gap-1.5 text-[12px] font-medium transition-colors disabled:opacity-60 disabled:cursor-not-allowed shrink-0",
                tone === "primary" && "bg-sky-600 hover:bg-sky-700 text-white",
                tone === "ghost" && "border border-slate-200 hover:border-slate-300 text-slate-700 hover:text-slate-900 bg-white",
                tone === "danger" && "border border-red-200 text-red-700 hover:bg-red-50 bg-white",
            )}
        >
            {busy ? "Working…" : children}
        </button>
    );
}

export function Dialog({
    open,
    onClose,
    title,
    busy = false,
    children,
    footer,
}: {
    open: boolean;
    onClose: () => void;
    title: string;
    busy?: boolean;
    children: React.ReactNode;
    footer: React.ReactNode;
}) {
    React.useEffect(() => {
        if (!open) return;
        const onKey = (e: KeyboardEvent) => {
            if (e.key !== "Escape" || busy) return;
            // A picker or the confirm on top owns this Escape. The email editor
            // keeps an empty floating layer mounted, which does not count.
            if (document.querySelector("[data-floating]:not(:empty), [role='alertdialog']")) return;
            e.preventDefault();
            onClose();
        };
        document.addEventListener("keydown", onKey);
        return () => document.removeEventListener("keydown", onKey);
    }, [open, busy, onClose]);
    return (
        <AnimatePresence>
            {open && (
                <motion.div
                    initial={{ opacity: 0 }}
                    animate={{ opacity: 1 }}
                    exit={{ opacity: 0 }}
                    transition={{ duration: 0.12 }}
                    className="fixed inset-0 z-50 bg-slate-900/30 flex items-end sm:items-center justify-center sm:p-6"
                    onMouseDown={() => !busy && onClose()}
                >
                    <motion.div
                        role="dialog"
                        aria-modal="true"
                        aria-label={title}
                        initial={{ y: 12, opacity: 0 }}
                        animate={{ y: 0, opacity: 1 }}
                        exit={{ y: 12, opacity: 0 }}
                        transition={{ duration: 0.16 }}
                        className="w-full sm:max-w-lg max-h-[90vh] flex flex-col bg-white rounded-t-lg sm:rounded-lg border border-slate-200 shadow-xl"
                        onMouseDown={(e) => e.stopPropagation()}
                    >
                        <div className="h-11 px-4 flex items-center border-b border-slate-200 shrink-0">
                            <span className="text-[13px] font-medium text-slate-900">{title}</span>
                            <button
                                type="button"
                                aria-label="Close"
                                onClick={onClose}
                                disabled={busy}
                                className="ml-auto size-7 rounded-md inline-flex items-center justify-center text-slate-400 hover:text-slate-900 hover:bg-slate-100"
                            >
                                <XIcon className="w-3.5 h-3.5" />
                            </button>
                        </div>
                        <div className="p-4 space-y-4 overflow-y-auto">{children}</div>
                        <div className="px-4 py-3 border-t border-slate-200 flex justify-end gap-1.5 shrink-0">{footer}</div>
                    </motion.div>
                </motion.div>
            )}
        </AnimatePresence>
    );
}
