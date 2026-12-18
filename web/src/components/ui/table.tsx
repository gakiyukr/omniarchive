import * as React from "react";
import { cn } from "../../lib/utils";

function TableRoot({
  className,
  ...props
}: React.HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("w-full min-w-0", className)} {...props} />;
}

function TableScrollContainer({
  className,
  ...props
}: React.HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn("w-full overflow-x-auto rounded-xl", className)}
      {...props}
    />
  );
}

function TableContent({
  className,
  ...props
}: React.TableHTMLAttributes<HTMLTableElement>) {
  return (
    <table
      className={cn("w-full border-collapse text-left text-sm", className)}
      {...props}
    />
  );
}

function TableHeader({
  className,
  children,
  ...props
}: React.HTMLAttributes<HTMLTableSectionElement>) {
  return (
    <thead
      className={cn(
        "border-b border-line bg-panel2/60 text-xs font-medium text-dim",
        className,
      )}
      {...props}
    >
      <tr>{children}</tr>
    </thead>
  );
}

interface TableColumnProps extends React.ThHTMLAttributes<HTMLTableCellElement> {
  isRowHeader?: boolean;
}

function TableColumn({
  className,
  isRowHeader: _isRowHeader,
  ...props
}: TableColumnProps) {
  return (
    <th
      className={cn("px-4 py-2.5 text-left font-medium whitespace-nowrap", className)}
      {...props}
    />
  );
}

function TableBody({
  className,
  ...props
}: React.HTMLAttributes<HTMLTableSectionElement>) {
  return (
    <tbody
      className={cn("divide-y divide-line/80 text-sm text-main", className)}
      {...props}
    />
  );
}

interface TableRowProps extends React.HTMLAttributes<HTMLTableRowElement> {
  onAction?: () => void;
}

function TableRow({
  className,
  onAction,
  onClick,
  ...props
}: TableRowProps) {
  return (
    <tr
      onClick={(e) => {
        onClick?.(e);
        if (!onAction || e.defaultPrevented) return;
        const target = e.target as HTMLElement | null;
        if (target?.closest("button, a, input, select, textarea, [role='checkbox']")) {
          return;
        }
        onAction();
      }}
      className={cn(
        "transition-colors hover:bg-panel2/45",
        onAction && "cursor-pointer",
        className,
      )}
      {...props}
    />
  );
}

function TableCell({
  className,
  ...props
}: React.TdHTMLAttributes<HTMLTableCellElement>) {
  return (
    <td
      className={cn("px-4 py-2.5 align-middle", className)}
      {...props}
    />
  );
}

export const Table = Object.assign(TableRoot, {
  ScrollContainer: TableScrollContainer,
  Content: TableContent,
  Header: TableHeader,
  Column: TableColumn,
  Body: TableBody,
  Row: TableRow,
  Cell: TableCell,
});
