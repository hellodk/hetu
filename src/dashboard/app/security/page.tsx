import { redirect } from 'next/navigation'

export default function SecurityRedirectPage() {
  redirect('/health?tab=security')
}
