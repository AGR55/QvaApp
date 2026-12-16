import React from "react";
import { ToggleGroup, ToggleGroupItem } from "./ui/toggle-group.tsx";

const cx = (...values) => values.filter(Boolean).join(" ");

export function Tabs({ items, value, onChange, className }) {
  return <ToggleGroup type="single" value={value} onValueChange={(nextValue) => nextValue && onChange(nextValue)} className={cx("ui-tabs", className)}>{items.map((item) => <ToggleGroupItem key={item.value} value={item.value} className={value === item.value ? "selected" : ""}>{item.label}</ToggleGroupItem>)}</ToggleGroup>;
}
