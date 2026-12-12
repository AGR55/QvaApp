import React from "react";
import { X } from "lucide-react";
import { Brand } from "./brand.jsx";
import { Button, IconButton } from "./ui.jsx";
import {
  Sheet,
  SheetClose,
  SheetContent,
  SheetHeader,
  SheetTitle,
} from "./ui/sheet.tsx";

// Se carga solo la primera vez que se abre el menú móvil. Mantiene el árbol de
// Radix fuera del bundle inicial sin cambiar la estructura ni la accesibilidad
// del panel.
export function MobileNav({ open, onOpenChange, groups, view, onNavigate }) {
  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent
        side="left"
        showCloseButton={false}
        className="mobile-nav-panel"
        aria-label="Navegación principal"
      >
        <SheetHeader className="mobile-nav-heading">
          <SheetTitle>
            <Brand className="mobile-brand" />
            <span className="sr-only"> · Secciones</span>
          </SheetTitle>
          <SheetClose asChild>
            <IconButton
              variant="ghost"
              aria-label="Cerrar menú"
              title="Cerrar menú"
            >
              <X aria-hidden="true" />
            </IconButton>
          </SheetClose>
        </SheetHeader>
        <nav id="mobile-navigation" aria-label="Secciones">
          {groups.map((group) => (
            <div key={group.label} className="mobile-nav-group">
              <p className="nav-group-label">{group.label}</p>
              {group.items.map(([key, text, Icon]) => (
                <Button
                  key={key}
                  variant="ghost"
                  className={view === key ? "active" : ""}
                  aria-current={view === key ? "page" : undefined}
                  onClick={() => onNavigate(key)}
                >
                  <Icon data-icon="inline-start" aria-hidden="true" />
                  <span>{text}</span>
                </Button>
              ))}
            </div>
          ))}
        </nav>
      </SheetContent>
    </Sheet>
  );
}
