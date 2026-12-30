import { redirect } from 'next/navigation'

export default function TriageRedirectPage() {
  redirect('/health?tab=triage')
}
