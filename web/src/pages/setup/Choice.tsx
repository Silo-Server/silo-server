import type { ReactNode } from "react";

import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";

/** A switch with what it does under its name. */
export function Choice({
  id,
  label,
  checked,
  disabled,
  onChange,
  footer,
  children,
}: {
  id: string;
  label: string;
  checked: boolean;
  disabled?: boolean;
  onChange: (on: boolean) => void;
  /** Below both, for more than a description. */
  footer?: ReactNode;
  children: ReactNode;
}) {
  return (
    <li className="setup-choice">
      <div className="min-w-0 flex-1">
        <Label htmlFor={id} className="text-base leading-snug font-semibold">
          {label}
        </Label>
        <div id={`${id}-about`} className="setup-choice-about">
          {children}
        </div>
      </div>
      <Switch
        id={id}
        checked={checked}
        disabled={disabled}
        aria-describedby={`${id}-about`}
        onCheckedChange={onChange}
      />
      {footer}
    </li>
  );
}

/** A yes or no that can wait for an answer, where a switch would already give one. */
export function Question({
  id,
  title,
  allow,
  deny,
  answer,
  error,
  onAnswer,
  children,
}: {
  /** Also the id of the first answer, for moving focus to it. */
  id: string;
  title: string;
  allow: string;
  deny: string;
  answer: boolean | undefined;
  error?: string;
  onAnswer: (allowed: boolean) => void;
  children: ReactNode;
}) {
  return (
    <li className="setup-question">
      <p id={`${id}-title`} className="text-base leading-snug font-semibold">
        {title}
      </p>
      <div id={`${id}-about`} className="setup-choice-about">
        {children}
      </div>
      <div
        role="radiogroup"
        aria-labelledby={`${id}-title`}
        aria-describedby={error ? `${id}-about ${id}-error` : `${id}-about`}
        aria-invalid={error ? true : undefined}
        className="setup-types setup-answers"
      >
        {[true, false].map((value) => (
          <label key={String(value)} className="setup-type">
            <input
              id={value ? id : undefined}
              type="radio"
              name={id}
              checked={answer === value}
              onChange={() => onAnswer(value)}
            />
            {value ? allow : deny}
          </label>
        ))}
      </div>
      {error ? (
        <p id={`${id}-error`} role="alert" className="text-destructive text-xs">
          {error}
        </p>
      ) : null}
    </li>
  );
}
