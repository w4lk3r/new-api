/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { ChevronLeft, ChevronRight } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'

export const INVITATION_PAGE_SIZE = 20

interface TablePagerProps {
  page: number
  total: number
  onPageChange: (page: number) => void
}

export function InvitationPager(props: TablePagerProps) {
  const { t } = useTranslation()
  const totalPages = Math.max(1, Math.ceil(props.total / INVITATION_PAGE_SIZE))
  if (props.total <= INVITATION_PAGE_SIZE) return null

  return (
    <div className='flex items-center justify-end gap-2 pt-3'>
      <span className='text-muted-foreground text-xs'>
        {t('Page {{page}} of {{total}}', {
          page: props.page,
          total: totalPages,
        })}
      </span>
      <Button
        variant='outline'
        size='icon-sm'
        disabled={props.page <= 1}
        onClick={() => props.onPageChange(props.page - 1)}
        aria-label={t('Previous page')}
      >
        <ChevronLeft />
      </Button>
      <Button
        variant='outline'
        size='icon-sm'
        disabled={props.page >= totalPages}
        onClick={() => props.onPageChange(props.page + 1)}
        aria-label={t('Next page')}
      >
        <ChevronRight />
      </Button>
    </div>
  )
}

export function RewardTypeBadge(props: { type: 'signup' | 'recharge' }) {
  const { t } = useTranslation()
  return (
    <StatusBadge
      label={
        props.type === 'signup' ? t('Signup Reward') : t('Recharge Commission')
      }
      variant={props.type === 'signup' ? 'neutral' : 'success'}
      copyable={false}
    />
  )
}
