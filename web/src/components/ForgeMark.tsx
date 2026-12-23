import { useId } from 'react'

// Same shield, orbit and four-point star geometry as Art.java.
const shield = 'M0 -41C8 -41 18 -33 31 -30Q37 -28 37 -21L36 1C35 20 19 34 4 41Q0 43 -4 41C-19 34 -35 20 -36 1L-37 -21Q-37 -28 -31 -30C-18 -33 -8 -41 0 -41Z'
const star = 'M0 -1C.15 -.24 .24 -.15 1 0C.24 .15 .15 .24 0 1C-.15 .24 -.24 .15 -1 0C-.24 -.15 -.15 -.24 0 -1Z'

export function ForgeMark({ hero = false, className = 'size-10' }: { hero?: boolean; className?: string }) {
  const id = useId()
  return (
    <svg data-forge="" aria-hidden="true" className={className} viewBox={hero ? '-146 -75 292 150' : '-49 -49 98 98'}>
      <defs>
        <linearGradient id={id} x1="-33" y1="-39" x2="22" y2="39" gradientUnits="userSpaceOnUse">
          <stop stopColor="#46dafa" /><stop offset=".5" stopColor="#2484ff" /><stop offset="1" stopColor="#3051e2" />
        </linearGradient>
        <clipPath id={`${id}-cut`}><path d={shield} /></clipPath>
        <radialGradient id={`${id}-glow`}><stop stopColor="#68bbff" stopOpacity=".32" /><stop offset="1" stopColor="#6793ff" stopOpacity="0" /></radialGradient>
      </defs>
      {hero && <>
        <ellipse rx="115" ry="75" fill={`url(#${id}-glow)`} />
        <g transform="rotate(-16)" stroke="#6599e7" fill="none">
          <ellipse rx="110" ry="31" opacity=".5" /><ellipse rx="124" ry="41" opacity=".25" />
          <circle cx="-96" cy="-15" r="3.6" fill="#4f87ec" /><circle cx="86" cy="19" r="3" fill="#7abaef" />
        </g>
        <path d={star} transform="translate(71 -41) scale(8)" fill="#407afa" />
        <path d={star} transform="translate(85 -50) scale(3)" fill="#8fb6ff" />
        <path d={star} transform="translate(-63 45) scale(6)" fill="#7fa5ff" />
      </>}
      <g transform={hero ? 'scale(1.17)' : undefined}>
        <path d={shield} transform="scale(1.12)" fill="#76afff" fillOpacity=".28" stroke="white" strokeOpacity=".6" />
        <path d={shield} fill={`url(#${id})`} stroke="white" strokeOpacity=".7" strokeWidth="1.3" />
        <g clipPath={`url(#${id}-cut)`}>
          <circle cx="-39" cy="-63" r="75" fill="white" opacity=".15" />
          <circle cx="44" cy="54" r="67" fill="#2830da" opacity=".14" />
        </g>
        <path d={star} transform="translate(0 -1) scale(22)" fill="white" />
      </g>
    </svg>
  )
}
