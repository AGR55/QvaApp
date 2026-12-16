import React from "react";
import {
  Select as ShadcnSelect,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "./ui/select.tsx";

const cx = (...values) => values.filter(Boolean).join(" ");

// Vive fuera de `ui.jsx` para que el entry, que solo usa Button/IconButton, no
// cargue Radix Select ni floating-ui.
export function Select({ id, value, defaultValue, disabled, onValueChange, placeholder, options, className, ...props }) {
  return <ShadcnSelect value={value} defaultValue={defaultValue} disabled={disabled} onValueChange={onValueChange} {...props}>
    <SelectTrigger id={id} className={cx("ui-select", className)}>
      <SelectValue placeholder={placeholder} />
    </SelectTrigger>
    <SelectContent>
      {options.map((option) => <SelectItem key={option.value} value={option.value} disabled={option.disabled}>{option.label}</SelectItem>)}
    </SelectContent>
  </ShadcnSelect>;
}
