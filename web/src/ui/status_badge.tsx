import "./badges.css";

export function StatusBadge({ status }: { status?: string }) {
  if (!status || status === "active") return null;
  return (
    <span className="status-badge" data-status={status}>
      {status}
    </span>
  );
}
