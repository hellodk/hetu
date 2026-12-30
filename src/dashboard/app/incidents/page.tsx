import { redirect } from 'next/navigation'

export default function IncidentsRedirectPage() {
  redirect('/health?tab=incidents')
}
