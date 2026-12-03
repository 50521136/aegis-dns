import * as React from 'react'
import { cn } from '@/lib/utils'

interface PageHeaderProps {
  title: string
  description?: string
  icon?: React.ReactNode
  actions?: React.ReactNode
  className?: string
  headingLevel?: 1 | 2
}

export function PageHeader({ title, description, icon, actions, className, headingLevel = 1 }: PageHeaderProps) {
  const Heading = headingLevel === 2 ? 'h2' : 'h1'
  return (
    <div
      className={cn(
        'flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between',
        className,
      )}
    >
      <div className="flex items-start gap-3">
        {icon && (
          <div className="m-pill mt-0.5 flex size-10 shrink-0 items-center justify-center rounded-xl text-primary">
            {icon}
          </div>
        )}
        <div className="min-w-0">
          <Heading className={cn('font-semibold leading-tight', headingLevel === 2 ? 'text-lg' : 'text-2xl tracking-tight')}>{title}</Heading>
          {description && <p className="mt-1 text-sm text-muted-foreground">{description}</p>}
        </div>
      </div>
      {actions && <div className="flex flex-wrap items-center gap-2">{actions}</div>}
    </div>
  )
}
