"use client";

import { motion } from "motion/react";
import { useReducedMotion } from "@multica/core/appearance";
import { ArrowDown, ArrowUp } from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import { UI_EASE_IN, UI_EASE_OUT, UI_MOTION_DURATION } from "@multica/ui/lib/motion";
import { cn } from "@multica/ui/lib/utils";
import { useT } from "../../i18n";

/**
 * Floating "Jump to last read" pill, shown while a DM opened with unread
 * replies has its last-read divider scrolled out of view. The arrow points
 * toward the divider. It sits top-center, clear of the bottom-center "Jump to
 * latest" button and the bottom-right next-mention button.
 */
export function JumpToLastReadButton({
  direction,
  onClick,
  className,
}: {
  /** Where the divider is relative to the viewport. */
  direction: "above" | "below";
  onClick: () => void;
  className?: string;
}) {
  const { t } = useT("chat");
  const reduceMotion = useReducedMotion();
  const Arrow = direction === "above" ? ArrowUp : ArrowDown;
  const offset = direction === "above" ? -8 : 8;
  return (
    <motion.div
      initial={reduceMotion ? false : { opacity: 0, y: offset, scale: 0.92 }}
      animate={{
        opacity: 1,
        y: 0,
        scale: 1,
        transition: { duration: reduceMotion ? 0 : UI_MOTION_DURATION.fast, ease: UI_EASE_OUT },
      }}
      exit={
        reduceMotion
          ? { opacity: 0, transition: { duration: 0 } }
          : { opacity: 0, scale: 0.92, transition: { duration: UI_MOTION_DURATION.micro, ease: UI_EASE_IN } }
      }
      className={cn("pointer-events-none", className)}
    >
      <Button
        type="button"
        variant="outline"
        size="sm"
        data-jump-to-last-read=""
        data-direction={direction}
        onClick={onClick}
        className="pointer-events-auto h-8 gap-1.5 rounded-lg bg-background px-3 shadow-menu dark:bg-background dark:hover:bg-muted"
      >
        <Arrow className="shrink-0" />
        {t(($) => $.message_list.jump_to_last_read)}
      </Button>
    </motion.div>
  );
}
